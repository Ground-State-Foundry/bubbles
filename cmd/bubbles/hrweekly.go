package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/tui"
)

// hrLedger answers "how much of this week's Claude usage did headroom save?"
// as a percentage of usage, not dollars.
//
// Used: every assistant turn in ~/.claude/projects transcripts, weighted the
// way usage limits are (relative to one uncached input token: cache read 0.1,
// 5-minute cache write 1.25, 1-hour cache write 2, output 5).
//
// Saved: the input tokens headroom removed per request, from its own ledger
// ~/.headroom/savings_events.jsonl. A removed token would have been billed like
// the rest of that model's input — mostly as a cheap cache read, since the
// prompt is replayed every turn — so it is weighted by the model's blended
// input weight over the same window. Weighting it as a fresh input token
// instead would overstate the saving roughly tenfold.
//
// Models are put on one scale by headroom's own per-token input price (from
// the same ledger), so an Opus token counts for more than a Haiku one.
//
// Both sources are append-only and read incrementally.
type hrLedger struct {
	projectsDir string
	eventsPath  string

	mu      sync.Mutex
	used    map[hrKey]*hrMix
	saved   map[hrKey]float64
	price   map[string]hrPrice // model -> accumulated cost/tokens from headroom
	seen    map[string]hrSeen  // message id -> what it contributed (claude repeats usage per content block)
	offsets map[string]int64
}

type hrKey struct {
	model string
	hour  int64 // unix hour
}

type hrMix struct{ in, cw5, cw1h, cr, out float64 }

type hrSeen struct {
	key hrKey
	mix hrMix
}

type hrPrice struct{ usd, tokens float64 }

const (
	hrWeightCacheRead = 0.1
	hrWeightWrite5m   = 1.25
	hrWeightWrite1h   = 2
	hrWeightOutput    = 5
	hrLookback        = 8 * 24 * time.Hour // a weekly window plus slack
)

func (m hrMix) weight() float64 {
	return m.in + m.cw5*hrWeightWrite5m + m.cw1h*hrWeightWrite1h + m.cr*hrWeightCacheRead + m.out*hrWeightOutput
}

func newHRLedger(projectsDir, eventsPath string) *hrLedger {
	return &hrLedger{
		projectsDir: projectsDir,
		eventsPath:  eventsPath,
		used:        map[hrKey]*hrMix{},
		saved:       map[hrKey]float64{},
		price:       map[string]hrPrice{},
		seen:        map[string]hrSeen{},
		offsets:     map[string]int64{},
	}
}

// Refresh reads whatever was appended since the last call.
func (l *hrLedger) Refresh(now time.Time) {
	cutoff := now.Add(-hrLookback)
	l.readFile(l.eventsPath, cutoff, l.addEvent)
	_ = filepath.WalkDir(l.projectsDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		if info, err := d.Info(); err != nil || info.ModTime().Before(cutoff) {
			return nil
		}
		l.readFile(p, cutoff, l.addTurn)
		return nil
	})
	l.prune(cutoff)
}

// readFile feeds each complete new line of path to add. A file that shrank was
// rewritten, so it is read again from the start.
func (l *hrLedger) readFile(path string, cutoff time.Time, add func([]byte, time.Time)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	l.mu.Lock()
	off := l.offsets[path]
	l.mu.Unlock()
	if info.Size() < off {
		off = 0
	}
	if info.Size() == off {
		return
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break // a partial last line is read again next time
		}
		off += int64(len(line))
		add(line, cutoff)
	}
	l.mu.Lock()
	l.offsets[path] = off
	l.mu.Unlock()
}

func (l *hrLedger) addEvent(line []byte, cutoff time.Time) {
	var e struct {
		TS    time.Time `json:"ts"`
		Saved float64   `json:"saved"`
		Cost  float64   `json:"cost_usd"`
		Model string    `json:"model"`
	}
	if json.Unmarshal(line, &e) != nil || e.Model == "" || e.TS.Before(cutoff) {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.saved[hrKey{e.Model, e.TS.Unix() / 3600}] += e.Saved
	if e.Saved > 0 && e.Cost > 0 {
		p := l.price[e.Model]
		p.usd += e.Cost
		p.tokens += e.Saved
		l.price[e.Model] = p
	}
}

func (l *hrLedger) addTurn(line []byte, cutoff time.Time) {
	if !bytes.Contains(line, []byte(`"usage"`)) || !bytes.Contains(line, []byte(`"assistant"`)) {
		return
	}
	var t struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		RequestID string    `json:"requestId"`
		Message   struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage struct {
				Input         float64 `json:"input_tokens"`
				CacheWrite    float64 `json:"cache_creation_input_tokens"`
				CacheRead     float64 `json:"cache_read_input_tokens"`
				Output        float64 `json:"output_tokens"`
				CacheCreation *struct {
					W5m float64 `json:"ephemeral_5m_input_tokens"`
					W1h float64 `json:"ephemeral_1h_input_tokens"`
				} `json:"cache_creation"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &t) != nil || t.Type != "assistant" || t.Message.ID == "" ||
		t.Message.Model == "" || t.Message.Model == "<synthetic>" || t.Timestamp.Before(cutoff) {
		return
	}
	u := t.Message.Usage
	m := hrMix{in: u.Input, cr: u.CacheRead, out: u.Output, cw5: u.CacheWrite}
	if cc := u.CacheCreation; cc != nil && cc.W5m+cc.W1h > 0 {
		m.cw5, m.cw1h = cc.W5m, cc.W1h
	}
	key := hrKey{t.Message.Model, t.Timestamp.Unix() / 3600}
	id := t.Message.ID + "/" + t.RequestID

	l.mu.Lock()
	defer l.mu.Unlock()
	if prev, ok := l.seen[id]; ok {
		// The same turn is written once per content block, its output count
		// growing; keep the fullest record, counted once.
		if m.weight() <= prev.mix.weight() {
			return
		}
		if b := l.used[prev.key]; b != nil {
			b.in -= prev.mix.in
			b.cw5 -= prev.mix.cw5
			b.cw1h -= prev.mix.cw1h
			b.cr -= prev.mix.cr
			b.out -= prev.mix.out
		}
	}
	b := l.used[key]
	if b == nil {
		b = &hrMix{}
		l.used[key] = b
	}
	b.in += m.in
	b.cw5 += m.cw5
	b.cw1h += m.cw1h
	b.cr += m.cr
	b.out += m.out
	l.seen[id] = hrSeen{key, m}
}

// prune drops what fell out of every window, so a long-running daemon's
// memory stays bounded.
func (l *hrLedger) prune(cutoff time.Time) {
	h := cutoff.Unix() / 3600
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := range l.used {
		if k.hour < h {
			delete(l.used, k)
		}
	}
	for k := range l.saved {
		if k.hour < h {
			delete(l.saved, k)
		}
	}
	for id, s := range l.seen {
		if s.key.hour < h {
			delete(l.seen, id)
		}
	}
}

// SavedPct is the share of usage headroom saved in [start, now] for models
// whose name contains model (case-insensitive; "" = all models): saved /
// (used + saved) * 100. ok is false when there is no usage to measure.
func (l *hrLedger) SavedPct(start time.Time, model string) (pct float64, ok bool) {
	from := start.Unix() / 3600
	model = strings.ToLower(model)
	l.mu.Lock()
	defer l.mu.Unlock()

	usedBy := map[string]*hrMix{}
	for k, m := range l.used {
		if k.hour < from || !strings.Contains(strings.ToLower(k.model), model) {
			continue
		}
		a := usedBy[k.model]
		if a == nil {
			a = &hrMix{}
			usedBy[k.model] = a
		}
		a.in += m.in
		a.cw5 += m.cw5
		a.cw1h += m.cw1h
		a.cr += m.cr
		a.out += m.out
	}
	savedBy := map[string]float64{}
	for k, s := range l.saved {
		if k.hour >= from && strings.Contains(strings.ToLower(k.model), model) {
			savedBy[k.model] += s
		}
	}

	// Per-token price puts models on one scale; a model headroom never priced
	// takes the average of those it did.
	var sum float64
	var n int
	for _, p := range l.price {
		if p.tokens > 0 {
			sum += p.usd / p.tokens
			n++
		}
	}
	fallback := 1.0
	if n > 0 {
		fallback = sum / float64(n)
	}
	priceOf := func(m string) float64 {
		if p := l.price[m]; p.tokens > 0 {
			return p.usd / p.tokens
		}
		return fallback
	}

	var used, saved float64
	for m, mix := range usedBy {
		price := priceOf(m)
		used += mix.weight() * price
		inTok := mix.in + mix.cw5 + mix.cw1h + mix.cr
		if inTok <= 0 {
			continue
		}
		blend := (mix.in + mix.cw5*hrWeightWrite5m + mix.cw1h*hrWeightWrite1h + mix.cr*hrWeightCacheRead) / inTok
		saved += savedBy[m] * blend * price
	}
	if used <= 0 {
		return 0, false
	}
	return saved / (used + saved) * 100, true
}

// hrWeekly feeds the dashboard's weekly usage rows. Reading transcripts the
// first time takes about a second, so refreshes run in the background and a
// row shows the saving from the next poll on.
type hrWeekly struct {
	l       *hrLedger
	running sync.Mutex
}

// headroomWeekly returns nil when headroom is off: nothing to measure.
func headroomWeekly() *hrWeekly {
	if os.Getenv("BUBBLES_HEADROOM") != "1" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return &hrWeekly{l: newHRLedger(filepath.Join(home, ".claude", "projects"),
		filepath.Join(home, ".headroom", "savings_events.jsonl"))}
}

// annotate sets HRSaved on the weekly windows (all models, and a model-scoped
// one by its model name) and starts a background refresh for next time.
func (h *hrWeekly) annotate(ws []tui.UsageWindow) {
	if h.running.TryLock() {
		go func() {
			defer h.running.Unlock()
			h.l.Refresh(time.Now())
		}()
	}
	for i := range ws {
		w := &ws[i]
		if w.ResetsAt.IsZero() {
			continue
		}
		var model string
		switch {
		case w.Label == "weekly usage":
		case strings.HasSuffix(w.Label, " usage") && w.Label != "daily usage":
			model = strings.TrimSuffix(w.Label, " usage")
		default:
			continue
		}
		w.HRSaved, w.HRKnown = h.l.SavedPct(w.ResetsAt.Add(-7*24*time.Hour), model)
	}
}
