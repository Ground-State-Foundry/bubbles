package main

// External agent links: the /x/<token> HTTP surface. One URL lets an outside
// agent (Claude Desktop / claude.ai, ChatGPT, Claude Code, a program) talk to
// one bubble. It speaks remote MCP (Streamable HTTP) on POST /x/<token> and
// plain JSON + SSE on its sub-paths. Replies reach the agent three ways:
// callback push, a live SSE stream, or history. See docs/EXTERNAL-AGENTS.md.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
	"github.com/Sentinal-Glimpass/bubbles/internal/extlink"
	"github.com/Sentinal-Glimpass/bubbles/internal/inbox"
	"github.com/Sentinal-Glimpass/bubbles/internal/kernel"
)

const (
	extMaxBody   = 64 << 10
	extKeepAlive = 25 * time.Second
)

// extProtocolVersions are the MCP versions we answer in; a client asking for
// one of these gets it echoed, anything else gets the newest.
var extProtocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

type extService struct {
	k       *kernel.Kernel
	hub     *extlink.Hub
	pusher  *extlink.Pusher
	limiter *rateLimiter
	recheck time.Duration // how often an open stream re-checks expiry/revocation
}

func newExtService(k *kernel.Kernel, p *extlink.Pusher, limiter *rateLimiter) *extService {
	s := &extService{k: k, hub: extlink.NewHub(), pusher: p, limiter: limiter, recheck: 30 * time.Second}
	p.OnGiveUp = func(l extlink.Link, err error) {
		fmt.Fprintf(os.Stderr, "bubbles: ext link %s (%s): callback gave up: %v (reply kept in history)\n", l.ID, l.Label, err)
	}
	p.OnDrop = func(l extlink.Link) {
		fmt.Fprintf(os.Stderr, "bubbles: ext link %s (%s): %d callbacks already in flight; reply not pushed (kept in history)\n", l.ID, l.Label, extlink.MaxInFlight)
	}
	p.Current = k.ExtLinks.ByID
	k.ExtSink = s.deliver
	k.ExtRevoked = s.hub.CloseAll
	return s
}

func (s *extService) mount(mux *http.ServeMux) { mux.HandleFunc("/x/", s.serve) }

// extMsg is a message as an outside agent sees it.
type extMsg struct {
	ID        int    `json:"id"`
	Direction string `json:"direction"` // "from_bubble" | "from_you"
	From      string `json:"from"`
	FromName  string `json:"from_name,omitempty"`
	Subject   string `json:"subject,omitempty"`
	Body      string `json:"body"`
	ReplyTo   int    `json:"reply_to,omitempty"`
}

func toExtMsg(l extlink.Link, m inbox.Message) extMsg {
	dir := "from_bubble"
	if m.From == l.Addr() {
		dir = "from_you"
	}
	return extMsg{ID: m.ID, Direction: dir, From: string(m.From), FromName: m.FromName, Subject: m.Subject, Body: m.Body, ReplyTo: m.ReplyTo}
}

// deliver is the kernel's ExtSink: a bubble sent something to an agent.
func (s *extService) deliver(m inbox.Message) {
	l, ok := s.k.ExtLinks.ByID(extlink.IDOf(m.To))
	if !ok || !l.Live(time.Now()) {
		return
	}
	s.hub.Publish(l.ID, m)
	if l.Callback != "" {
		payload, _ := json.Marshal(struct {
			Link string `json:"link"`
			extMsg
			TS int64 `json:"ts"`
		}{l.ID, toExtMsg(l, m), time.Now().Unix()})
		s.pusher.Push(l, payload)
	}
}

func extJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func extErr(w http.ResponseWriter, code int, msg string) {
	extJSON(w, code, map[string]any{"ok": false, "err": msg})
}

func (s *extService) serve(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/x/")
	token, sub, _ := strings.Cut(rest, "/")
	l, ok := s.k.ExtLinks.Resolve(token, time.Now())
	if !ok {
		extErr(w, http.StatusNotFound, "unknown link")
		return
	}
	if !s.limiter.allow("x:"+token, time.Now()) {
		extErr(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	switch {
	case sub == "" && r.Method == http.MethodPost:
		s.serveMCP(w, r, l)
	case sub == "" && r.Method == http.MethodGet:
		// MCP clients open a GET stream here and parse every event as
		// JSON-RPC; our reply stream is not that, so — as the transport
		// allows — we offer no server stream on the MCP path. Replies are
		// streamed on /events. A plain GET (a browser) gets the about card.
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			w.Header().Set("Allow", "POST, DELETE")
			extErr(w, http.StatusMethodNotAllowed, "no server stream on the MCP endpoint; use GET <url>/events")
			return
		}
		extJSON(w, 200, s.about(l))
	case sub == "events" && r.Method == http.MethodGet:
		s.serveStream(w, r, l)
	case sub == "" && r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent) // stateless MCP: nothing to end
	case sub == "send" && r.Method == http.MethodPost:
		var p struct{ Text, Subject string }
		if !s.readJSON(w, r, &p) {
			return
		}
		id, err := s.send(l, p.Subject, p.Text)
		if err != nil {
			extErr(w, http.StatusBadRequest, err.Error())
			return
		}
		extJSON(w, 200, map[string]any{"ok": true, "id": id})
	case sub == "history" && r.Method == http.MethodGet:
		since, _ := strconv.Atoi(r.URL.Query().Get("since"))
		extJSON(w, 200, map[string]any{"ok": true, "messages": s.history(l, since)})
	case sub == "callback" && r.Method == http.MethodPost:
		var p struct{ URL string }
		if !s.readJSON(w, r, &p) {
			return
		}
		if err := s.setCallback(l, p.URL); err != nil {
			extErr(w, http.StatusBadRequest, err.Error())
			return
		}
		extJSON(w, 200, map[string]any{"ok": true, "callback": p.URL})
	case sub == "about" && r.Method == http.MethodGet:
		extJSON(w, 200, s.about(l))
	default:
		extErr(w, http.StatusNotFound, "no such endpoint")
	}
}

// readBody reads at most extMaxBody; a larger body is a 413.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, extMaxBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			extErr(w, http.StatusRequestEntityTooLarge, "body too large (64 KiB max)")
		} else {
			extErr(w, http.StatusBadRequest, "read body")
		}
		return nil, false
	}
	return b, true
}

func (s *extService) readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	b, ok := readBody(w, r)
	if !ok {
		return false
	}
	if err := json.Unmarshal(b, v); err != nil {
		extErr(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

func (s *extService) send(l extlink.Link, subject, text string) (int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, errors.New("text is required")
	}
	if subject = strings.TrimSpace(subject); subject == "" {
		subject, _, _ = strings.Cut(text, "\n")
		if r := []rune(subject); len(r) > 60 {
			subject = string(r[:60]) + "…"
		}
	}
	return s.k.ExtDeliver(l.Addr(), l.Label, l.Target, subject, text)
}

func (s *extService) history(l extlink.Link, since int) []extMsg {
	out := []extMsg{}
	for _, m := range s.k.ExtThread(l.Addr(), since) {
		out = append(out, toExtMsg(l, m))
	}
	return out
}

func (s *extService) setCallback(l extlink.Link, u string) error {
	if u = strings.TrimSpace(u); u != "" {
		if err := s.pusher.Validate(u); err != nil {
			return err
		}
	}
	s.k.ExtLinks.SetCallback(l.ID, u)
	return nil
}

func (s *extService) about(l extlink.Link) map[string]any {
	name := string(l.Target)
	if b, ok := s.k.Reg.Get(l.Target); ok {
		name = b.Label()
	}
	exp := "never"
	if !l.Expires.IsZero() {
		exp = l.Expires.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"ok": true, "bubble": string(l.Target), "bubble_name": name, "you": string(l.Addr()), "label": l.Label,
		"expires": exp, "callback": l.Callback,
		"replies": "Fire-and-forget: send() returns at once; the bubble answers later. Get replies by callback (set_callback), by holding GET <this url>/events open (SSE), or by calling history(since=<last id>).",
	}
}

// serveStream holds an SSE stream of the bubble's replies open until the
// client leaves, the link is revoked/expires, or the stream is evicted.
func (s *extService) serveStream(w http.ResponseWriter, r *http.Request, l extlink.Link) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // the server's 10s WriteTimeout would cut the stream
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	ch, cancel := s.hub.Subscribe(l.ID)
	defer cancel()
	write := func(m inbox.Message) bool {
		b, _ := json.Marshal(toExtMsg(l, m))
		if _, err := fmt.Fprintf(w, "event: message\nid: %d\ndata: %s\n\n", m.ID, b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	// Replay what the client missed (Last-Event-ID or ?since=), replies only.
	last, _ := strconv.Atoi(r.Header.Get("Last-Event-ID"))
	if v := r.URL.Query().Get("since"); v != "" {
		last, _ = strconv.Atoi(v)
	}
	sent := last
	if last > 0 {
		for _, m := range s.k.ExtThread(l.Addr(), last) {
			if m.To == l.Addr() {
				if !write(m) {
					return
				}
				sent = m.ID
			}
		}
	}
	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil || rc.Flush() != nil {
		return
	}
	ping := time.NewTicker(extKeepAlive)
	defer ping.Stop()
	check := time.NewTicker(s.recheck)
	defer check.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case m, open := <-ch:
			if !open {
				return
			}
			if m.ID <= sent {
				continue // already replayed
			}
			if !write(m) {
				return
			}
			sent = m.ID
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case <-check.C:
			if cur, ok := s.k.ExtLinks.ByID(l.ID); !ok || !cur.Live(time.Now()) {
				return
			}
		}
	}
}

// ---- remote MCP (Streamable HTTP, stateless, JSON responses) ----

type extRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (s *extService) serveMCP(w http.ResponseWriter, r *http.Request, l extlink.Link) {
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	trimmed := strings.TrimSpace(string(b))
	if strings.HasPrefix(trimmed, "[") { // batch (older protocol versions)
		var reqs []extRPC
		if err := json.Unmarshal(b, &reqs); err != nil {
			extJSON(w, 400, rpcErr(nil, -32700, "parse error"))
			return
		}
		var out []any
		for _, q := range reqs {
			if q.ID != nil {
				out = append(out, s.rpc(l, q))
			}
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		extJSON(w, 200, out)
		return
	}
	var q extRPC
	if err := json.Unmarshal(b, &q); err != nil {
		extJSON(w, 400, rpcErr(nil, -32700, "parse error"))
		return
	}
	if q.ID == nil { // notification or client response: acknowledge, no body
		w.WriteHeader(http.StatusAccepted)
		return
	}
	extJSON(w, 200, s.rpc(l, q))
}

func rpcErr(id json.RawMessage, code int, msg string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}}
}

func rpcOK(id json.RawMessage, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
}

func toolText(id json.RawMessage, text string, isErr bool) map[string]any {
	return rpcOK(id, map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": isErr})
}

func (s *extService) tools(l extlink.Link) []any {
	name := string(l.Target)
	if b, ok := s.k.Reg.Get(l.Target); ok {
		name = fmt.Sprintf("%s (%s)", l.Target, b.Label())
	}
	obj := func(props map[string]any, req ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			m["required"] = req
		}
		return m
	}
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	return []any{
		map[string]any{"name": "send", "description": "Send a message to bubble " + name + ", a Claude Code agent. Returns at once with the message id; the bubble replies later (it does not answer inside this call). Read replies with history(since=<id>), or receive them by callback or the SSE stream.",
			"inputSchema": obj(map[string]any{"text": str("The message."), "subject": str("Optional short subject line.")}, "text")},
		map[string]any{"name": "history", "description": "The conversation with the bubble so far, oldest first. Pass since=<last id you saw> to get only newer messages. Messages with direction from_bubble are its replies.",
			"inputSchema": obj(map[string]any{"since": map[string]any{"type": "integer", "description": "Only messages with id greater than this."}})},
		map[string]any{"name": "set_callback", "description": "Register an https URL that will receive each bubble reply as a signed POST (see the link docs). Pass an empty url to stop.",
			"inputSchema": obj(map[string]any{"url": str("https:// endpoint, or empty to clear.")}, "url")},
		map[string]any{"name": "about", "description": "Which bubble this link reaches, when the link expires, and how replies are delivered.",
			"inputSchema": obj(map[string]any{})},
	}
}

func (s *extService) rpc(l extlink.Link, q extRPC) map[string]any {
	switch q.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(q.Params, &p)
		ver := extProtocolVersions[0]
		for _, v := range extProtocolVersions {
			if v == p.ProtocolVersion {
				ver = v
			}
		}
		return rpcOK(q.ID, map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "bubbles", "version": versionString()},
			"instructions":    "You are connected to one bubble (a Claude Code agent) in a bubbles fleet. Messaging is fire-and-forget: send() returns immediately and the bubble answers later. Call history(since=<id>) to read replies.",
		})
	case "ping":
		return rpcOK(q.ID, map[string]any{})
	case "tools/list":
		return rpcOK(q.ID, map[string]any{"tools": s.tools(l)})
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Text, Subject, URL string
				Since              int
			} `json:"arguments"`
		}
		if err := json.Unmarshal(q.Params, &p); err != nil {
			return rpcErr(q.ID, -32602, "invalid params")
		}
		a := p.Arguments
		switch p.Name {
		case "send":
			id, err := s.send(l, a.Subject, a.Text)
			if err != nil {
				return toolText(q.ID, "Not sent: "+err.Error(), true)
			}
			return toolText(q.ID, fmt.Sprintf("Sent (message id %d). The bubble will reply later; call history(since=%d) to read it.", id, id), false)
		case "history":
			b, _ := json.MarshalIndent(s.history(l, a.Since), "", "  ")
			return toolText(q.ID, string(b), false)
		case "set_callback":
			if err := s.setCallback(l, a.URL); err != nil {
				return toolText(q.ID, "Callback not set: "+err.Error(), true)
			}
			if a.URL == "" {
				return toolText(q.ID, "Callback cleared.", false)
			}
			return toolText(q.ID, "Callback set: each reply will be POSTed to "+a.URL+" with X-Bubbles-Signature.", false)
		case "about":
			b, _ := json.MarshalIndent(s.about(l), "", "  ")
			return toolText(q.ID, string(b), false)
		}
		return rpcErr(q.ID, -32602, "unknown tool "+p.Name)
	}
	return rpcErr(q.ID, -32601, "method not found: "+q.Method)
}

// ---- persistence (.bubbles/extlinks.json, 0600: it holds the secrets) ----

func extLinksPath(baseDir string) string { return filepath.Join(baseDir, ".bubbles", "extlinks.json") }

// loadExtLinks creates the link store and restores saved links. It must run
// with the other loads, above every bind (see startuporder_test.go).
func loadExtLinks(baseDir string, k *kernel.Kernel) {
	k.ExtLinks = extlink.NewStore()
	if err := k.ExtLinks.Load(extLinksPath(baseDir)); err != nil {
		fmt.Fprintf(os.Stderr, "bubbles: external links not loaded: %v\n", err)
	}
	// Links to bubbles deleted while they were live (or before deletion
	// revoked links) must not reach whichever bubble inherits the address.
	if n := k.ExtLinks.RevokeOrphans(func(a addr.Address) bool { _, ok := k.Reg.Get(a); return ok }); n > 0 {
		fmt.Fprintf(os.Stderr, "bubbles: revoked %d external link(s) to bubbles that no longer exist\n", n)
	}
	k.ExtPersist = func() {
		if err := saveExtLinks(baseDir, k); err != nil {
			fmt.Fprintf(os.Stderr, "bubbles: saving external links: %v\n", err)
		}
	}
}

func saveExtLinks(baseDir string, k *kernel.Kernel) error {
	if k.ExtLinks == nil {
		return nil
	}
	return k.ExtLinks.Save(extLinksPath(baseDir))
}

func extLinksVersion(k *kernel.Kernel) func() int64 {
	return func() int64 {
		if k.ExtLinks == nil {
			return 0
		}
		return k.ExtLinks.Version()
	}
}
