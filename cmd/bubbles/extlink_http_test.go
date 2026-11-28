package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
	"github.com/Sentinal-Glimpass/bubbles/internal/extlink"
	"github.com/Sentinal-Glimpass/bubbles/internal/kernel"
	"github.com/Sentinal-Glimpass/bubbles/internal/runner"
)

type extFixture struct {
	k    *kernel.Kernel
	srv  *httptest.Server
	ext  *extService
	a    addr.Address
	link extlink.Link
}

func newExtFixture(t *testing.T) *extFixture {
	t.Helper()
	k := kernel.New(runner.NewFake())
	k.RelaunchProbe = 0
	a, err := k.Spawn(addr.Root, "scout", t.TempDir(), runner.SpawnOpts{Persona: "scout"})
	if err != nil {
		t.Fatal(err)
	}
	k.ExtLinks = extlink.NewStore()
	svc := newExtService(k, extlink.NewPusher(true), newRateLimiter(100, 100))
	mux := http.NewServeMux()
	svc.mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	k.WebhookBase = srv.URL
	l, err := k.CreateExtLink(a, "sam", 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return &extFixture{k: k, srv: srv, ext: svc, a: a, link: l}
}

func (f *extFixture) url(sub string) string { return f.k.ExtLinkURL(f.link) + sub }

func post(t *testing.T, url, body string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestExtRESTSendHistory(t *testing.T) {
	f := newExtFixture(t)
	code, out := post(t, f.url("/send"), `{"text":"what is 2+2?"}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("send: %d %v", code, out)
	}
	in := f.k.Inbox(f.a)
	if len(in) != 1 || !strings.Contains(in[0], "(sam)") || !strings.Contains(in[0], "2+2") {
		t.Fatalf("bubble inbox = %v", in)
	}
	inID := int(out["id"].(float64))
	if _, err := f.k.Send(f.a, f.link.Addr(), "re", "4", inID, false); err != nil {
		t.Fatal(err)
	}
	resp, _ := http.Get(f.url("/history?since=" + itoa(inID)))
	var h struct{ Messages []extMsg }
	_ = json.NewDecoder(resp.Body).Decode(&h)
	resp.Body.Close()
	if len(h.Messages) != 1 || h.Messages[0].Body != "4" || h.Messages[0].Direction != "from_bubble" {
		t.Fatalf("history = %+v", h.Messages)
	}
}

func TestExtBadTokenAndLimits(t *testing.T) {
	f := newExtFixture(t)
	if code, _ := post(t, f.srv.URL+"/x/nottoken/send", `{"text":"x"}`); code != 404 {
		t.Fatalf("bad token: %d", code)
	}
	if code, _ := post(t, f.url("/send"), `{"text":"`+strings.Repeat("a", 70<<10)+`"}`); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", code)
	}
	if code, _ := post(t, f.url("/send"), `{"text":"  "}`); code != 400 {
		t.Fatalf("empty text: %d", code)
	}
	f.k.RevokeExtLink(f.link.ID)
	if code, _ := post(t, f.url("/send"), `{"text":"x"}`); code != 404 {
		t.Fatalf("revoked link: %d", code)
	}
}

func TestExtCallbackSetAndPush(t *testing.T) {
	f := newExtFixture(t)
	got := make(chan string, 1)
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !extlink.Verify(f.link.Token, r.Header.Get("X-Bubbles-Timestamp"), b, r.Header.Get("X-Bubbles-Signature")) {
			t.Error("callback signature did not verify")
		}
		got <- string(b)
	}))
	defer recv.Close()
	if code, out := post(t, f.url("/callback"), `{"url":"`+recv.URL+`/hook"}`); code != 200 {
		t.Fatalf("set callback: %d %v", code, out)
	}
	if _, err := f.k.Send(f.a, f.link.Addr(), "re", "pushed!", 0, false); err == nil {
		t.Fatal("bubble should not reach the agent before it has written")
	}
	post(t, f.url("/send"), `{"text":"hello"}`)
	if _, err := f.k.Send(f.a, f.link.Addr(), "re", "pushed!", 0, false); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-got:
		if !strings.Contains(b, `"body":"pushed!"`) || !strings.Contains(b, `"link":"`+f.link.ID+`"`) {
			t.Fatalf("payload %s", b)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("callback never received the reply")
	}
	strict := newExtService(f.k, extlink.NewPusher(false), newRateLimiter(100, 100))
	mux := http.NewServeMux()
	strict.mount(mux)
	s2 := httptest.NewServer(mux)
	defer s2.Close()
	if code, _ := post(t, s2.URL+"/x/"+f.link.Token+"/callback", `{"url":"https://169.254.169.254/latest/meta-data"}`); code != 400 {
		t.Fatalf("metadata callback accepted: %d", code)
	}
}

// readEvents reads SSE "data:" payloads until n arrive or the stream ends.
func readEvents(t *testing.T, body io.Reader, n int) []extMsg {
	t.Helper()
	var out []extMsg
	sc := bufio.NewScanner(body)
	for sc.Scan() && len(out) < n {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			var m extMsg
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err != nil {
				t.Fatalf("bad event %q", line)
			}
			out = append(out, m)
		}
	}
	return out
}

func TestExtSSEStreamAndReplay(t *testing.T) {
	f := newExtFixture(t)
	post(t, f.url("/send"), `{"text":"hi"}`)
	first, _ := f.k.Send(f.a, f.link.Addr(), "re", "one", 0, false) // before anyone listens

	req, _ := http.NewRequest("GET", f.url("/events"), nil)
	req.Header.Set("Last-Event-ID", itoa(first-1))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	go func() {
		for f.ext.hub.Streams(f.link.ID) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		_, _ = f.k.Send(f.a, f.link.Addr(), "re", "two", 0, false)
	}()
	ev := readEvents(t, resp.Body, 2)
	if len(ev) != 2 || ev[0].Body != "one" || ev[1].Body != "two" {
		t.Fatalf("events = %+v", ev)
	}
}

func TestStreamClosesOnRevoke(t *testing.T) {
	f := newExtFixture(t)
	f.ext.recheck = 20 * time.Millisecond
	resp, err := http.Get(f.url("/events"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for f.ext.hub.Streams(f.link.ID) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	// Expire it behind the stream's back (no revoke hook): the recheck must
	// notice on its own.
	f.k.ExtLinks.Revoke(f.link.ID)
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, resp.Body); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream stayed open after the link was revoked")
	}
}

func mcp(t *testing.T, f *extFixture, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", f.url(""), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestExtMCP(t *testing.T) {
	f := newExtFixture(t)
	_, init := mcp(t, f, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	res := init["result"].(map[string]any)
	if res["protocolVersion"] != "2025-03-26" || res["capabilities"].(map[string]any)["tools"] == nil {
		t.Fatalf("initialize = %v", init)
	}
	_, list := mcp(t, f, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	names := map[string]bool{}
	for _, x := range list["result"].(map[string]any)["tools"].([]any) {
		names[x.(map[string]any)["name"].(string)] = true
	}
	for _, n := range []string{"send", "history", "set_callback", "about"} {
		if !names[n] {
			t.Fatalf("tool %s missing: %v", n, names)
		}
	}
	_, sent := mcp(t, f, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"send","arguments":{"text":"ping from mcp"}}}`)
	if r := sent["result"].(map[string]any); r["isError"] == true {
		t.Fatalf("send failed: %v", sent)
	}
	if in := f.k.Inbox(f.a); len(in) != 1 || !strings.Contains(in[0], "ping from mcp") {
		t.Fatalf("inbox %v", in)
	}
	_, _ = f.k.Send(f.a, f.link.Addr(), "re", "pong", 0, false)
	_, hist := mcp(t, f, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"history","arguments":{}}}`)
	text := hist["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "pong") || !strings.Contains(text, "ping from mcp") {
		t.Fatalf("history text %s", text)
	}
	_, bad := mcp(t, f, `{"jsonrpc":"2.0","id":5,"method":"nope"}`)
	if bad["error"] == nil {
		t.Fatalf("unknown method should error: %v", bad)
	}
}

func TestMCPNotificationAccepted(t *testing.T) {
	f := newExtFixture(t)
	code, _ := mcp(t, f, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if code != http.StatusAccepted {
		t.Fatalf("notification: %d, want 202", code)
	}
}

// Review #3: an MCP client's GET stream must not receive non-JSON-RPC events
// (or steal one of the link's /events slots): the bare path answers 405.
func TestMCPGetStreamNotOffered(t *testing.T) {
	f := newExtFixture(t)
	req, _ := http.NewRequest("GET", f.url(""), nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || f.ext.hub.Streams(f.link.ID) != 0 {
		t.Fatalf("bare SSE GET: %d, streams %d", resp.StatusCode, f.ext.hub.Streams(f.link.ID))
	}
}
