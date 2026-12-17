package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/tui"
)

func hrWrite(t *testing.T, path string, lines ...string) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		fmt.Fprintln(f, l)
	}
}

func hrTurn(ts time.Time, id, model string, in, cr, out int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"requestId":"r%s","message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`,
		ts.Format(time.RFC3339), id, id, model, in, cr, out)
}

func hrEvent(ts time.Time, model string, saved int, usdPerTok float64) string {
	return fmt.Sprintf(`{"ts":%q,"saved":%d,"cost_usd":%g,"model":%q}`, ts.Format(time.RFC3339), saved, float64(saved)*usdPerTok, model)
}

// The saving is a share of usage-weighted tokens, and a removed token is
// weighted like the input it would have been (here all cache reads, 0.1), not
// as a fresh input token.
func TestHRLedgerSavedShareOfUsage(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	tr := filepath.Join(dir, "projects", "p", "s.jsonl")
	ev := filepath.Join(dir, "events.jsonl")
	// 1000 cache-read tokens + 10 output = 100 + 50 = 150 usage units.
	// Repeated content-block lines of one turn count once (the fullest).
	hrWrite(t, tr,
		hrTurn(now.Add(-5*time.Hour), "m1", "claude-opus-5-5", 0, 1000, 5),
		hrTurn(now.Add(-5*time.Hour), "m1", "claude-opus-5-5", 0, 1000, 10))
	// 500 tokens removed -> 500 * 0.1 = 50 units. Share = 50/(150+50) = 25%.
	hrWrite(t, ev, hrEvent(now.Add(-5*time.Hour), "claude-opus-5-5", 500, 4e-6))

	l := newHRLedger(filepath.Join(dir, "projects"), ev)
	l.Refresh(now)
	pct, ok := l.SavedPct(now.Add(-7*24*time.Hour), "")
	if !ok || math.Abs(pct-25) > 0.01 {
		t.Fatalf("saved = %.2f%% (ok=%v), want 25%%", pct, ok)
	}
	if p, _ := l.SavedPct(now.Add(-7*24*time.Hour), "Opus"); math.Abs(p-25) > 0.01 {
		t.Fatalf("model-scoped saved = %.2f%%, want 25%%", p)
	}
	if _, ok := l.SavedPct(now.Add(-7*24*time.Hour), "fable"); ok {
		t.Fatal("a model with no usage must report no data")
	}

	// Incremental: only appended lines are read, and usage before the window
	// start is not counted (buckets are hourly, so keep them hours apart).
	hrWrite(t, tr, hrTurn(now.Add(-30*time.Minute), "m2", "claude-opus-5-5", 0, 1000, 10))
	l.Refresh(now)
	if pct, _ := l.SavedPct(now.Add(-7*24*time.Hour), ""); math.Abs(pct-50.0/350*100) > 0.01 {
		t.Fatalf("after append saved = %.2f%%, want %.2f%%", pct, 50.0/350*100)
	}
	if pct, ok := l.SavedPct(now.Add(-2*time.Hour), ""); !ok || pct != 0 {
		t.Fatalf("window start ignored: %.2f%%", pct)
	}
}

// Models are put on one scale by price: a saving on a 4x pricier model
// weighs 4x as much.
func TestHRLedgerWeighsModelsByPrice(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	tr := filepath.Join(dir, "projects", "p", "s.jsonl")
	ev := filepath.Join(dir, "events.jsonl")
	hrWrite(t, tr,
		hrTurn(now.Add(-time.Hour), "a", "claude-opus-5-5", 100, 0, 0),
		hrTurn(now.Add(-time.Hour), "b", "claude-haiku-5-5", 100, 0, 0))
	hrWrite(t, ev,
		hrEvent(now.Add(-time.Hour), "claude-opus-5-5", 100, 4e-6),
		hrEvent(now.Add(-time.Hour), "claude-haiku-5-5", 1, 1e-6))
	l := newHRLedger(filepath.Join(dir, "projects"), ev)
	l.Refresh(now)
	// used = 100*4 + 100*1 = 500; saved = 100*4 + 1*1 = 401.
	pct, _ := l.SavedPct(now.Add(-24*time.Hour), "")
	if want := 401.0 / 901 * 100; math.Abs(pct-want) > 0.01 {
		t.Fatalf("saved = %.2f%%, want %.2f%%", pct, want)
	}
}

// Each weekly window is measured over its own week and its own model; the
// 5-hour window is left alone.
func TestHRWeeklyAnnotatesWeeklyWindows(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	tr := filepath.Join(dir, "projects", "p", "s.jsonl")
	ev := filepath.Join(dir, "events.jsonl")
	hrWrite(t, tr, hrTurn(now.Add(-time.Hour), "f", "claude-fable-5-2", 0, 1000, 10))
	hrWrite(t, ev, hrEvent(now.Add(-time.Hour), "claude-fable-5-2", 500, 8e-6))
	h := &hrWeekly{l: newHRLedger(filepath.Join(dir, "projects"), ev)}
	h.l.Refresh(now)
	ws := []tui.UsageWindow{
		{Label: "daily usage", ResetsAt: now.Add(time.Hour)},
		{Label: "weekly usage", ResetsAt: now.Add(24 * time.Hour)},
		{Label: "Fable usage", ResetsAt: now.Add(24 * time.Hour)},
		{Label: "Opus usage", ResetsAt: now.Add(24 * time.Hour)},
	}
	h.running.Lock() // no background refresh in this test
	h.annotate(ws)
	if ws[0].HRKnown {
		t.Fatal("the 5-hour window must not be annotated")
	}
	if !ws[1].HRKnown || math.Abs(ws[1].HRSaved-25) > 0.01 || !ws[2].HRKnown || math.Abs(ws[2].HRSaved-25) > 0.01 {
		t.Fatalf("weekly/Fable = %+v %+v", ws[1], ws[2])
	}
	if ws[3].HRKnown {
		t.Fatal("Opus had no usage this week; it must show no figure")
	}
}
