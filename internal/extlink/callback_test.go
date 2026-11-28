package extlink

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestSignVerifies(t *testing.T) {
	sig := Sign("tok", 1700000000, []byte(`{"a":1}`))
	if !Verify("tok", "1700000000", []byte(`{"a":1}`), sig) {
		t.Fatal("own signature did not verify")
	}
	if Verify("tok", "1700000000", []byte(`{"a":2}`), sig) || Verify("other", "1700000000", []byte(`{"a":1}`), sig) {
		t.Fatal("tampered body or wrong token verified")
	}
	if len(sig) != len("sha256=")+64 || sig[:7] != "sha256=" {
		t.Fatalf("signature format %q", sig)
	}
}

func TestPushSignsAndRetriesUntil2xx(t *testing.T) {
	var calls atomic.Int32
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		ts := r.Header.Get("X-Bubbles-Timestamp")
		if _, err := strconv.ParseInt(ts, 10, 64); err != nil || !Verify("tok", ts, b, r.Header.Get("X-Bubbles-Signature")) {
			t.Errorf("bad signature on attempt %d", n)
		}
		if n < 3 {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(204)
		close(done)
	}))
	defer srv.Close()
	p := NewPusher(true)
	p.Backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	p.Push(Link{ID: "x", Token: "tok", Callback: srv.URL}, []byte(`{"body":"4"}`))
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("never succeeded; calls=%d", calls.Load())
	}
}

func TestPushGivesUpAfterSixAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(503) }))
	defer srv.Close()
	gaveUp := make(chan struct{})
	p := NewPusher(true)
	p.Backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	p.OnGiveUp = func(Link, error) { close(gaveUp) }
	p.Push(Link{ID: "x", Token: "tok", Callback: srv.URL}, []byte(`{}`))
	select {
	case <-gaveUp:
	case <-time.After(3 * time.Second):
		t.Fatal("never gave up")
	}
	if calls.Load() != 6 {
		t.Fatalf("attempts = %d, want 6", calls.Load())
	}
}

func TestCallbackBlocksPrivateAddresses(t *testing.T) {
	strict := NewPusher(false)
	for _, u := range []string{
		"http://example.com/hook",         // not https
		"https://127.0.0.1/hook",          // loopback
		"https://169.254.169.254/latest/", // cloud metadata
		"https://10.0.0.1/x", "https://192.168.1.5/x", "https://172.16.0.9/x",
		"https://100.64.0.1/x", // CGNAT
		"https://[::1]/x", "https://0.0.0.0/x",
		"ftp://example.com/", "not a url",
	} {
		if err := strict.Validate(u); err == nil {
			t.Errorf("Validate(%q) accepted a forbidden callback", u)
		}
	}
	if err := strict.Validate("https://example.com/hook"); err != nil {
		t.Errorf("public https rejected: %v", err)
	}
	// Dial-time check: a public-looking name that resolves to loopback is
	// still refused when the connection is made (DNS rebinding).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("reached a loopback server") }))
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL, nil)
	if resp, err := strict.Client.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("strict client connected to loopback")
	}
}

// Review #4: NAT64 / 6to4 wrappers and other special ranges are refused.
func TestCallbackBlocksEmbeddedPrivateIPv4(t *testing.T) {
	strict := NewPusher(false)
	for _, u := range []string{
		"https://[64:ff9b::a9fe:a9fe]/", "https://[64:ff9b::a00:1]/", "https://[64:ff9b:1::a9fe:a9fe]/",
		"https://[2002:a9fe:a9fe::]/", "https://0.1.2.3/", "https://198.18.0.1/", "https://192.0.0.1/",
	} {
		if err := strict.Validate(u); err == nil {
			t.Errorf("Validate(%q) accepted", u)
		}
	}
	if err := strict.Validate("https://[64:ff9b::808:808]/"); err != nil { // NAT64 of 8.8.8.8: public
		t.Errorf("public NAT64 address rejected: %v", err)
	}
}

// Review #6: retries stop once the link is revoked.
func TestPushStopsWhenLinkRevoked(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer srv.Close()
	var live atomic.Bool
	live.Store(true)
	p := NewPusher(true)
	p.Backoff = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond}
	l := Link{ID: "x", Token: "tok", Callback: srv.URL}
	p.Current = func(id string) (Link, bool) { return l, live.Load() }
	p.Push(l, []byte(`{}`))
	time.Sleep(10 * time.Millisecond)
	live.Store(false)
	time.Sleep(200 * time.Millisecond)
	if n := calls.Load(); n > 2 {
		t.Fatalf("pushed %d times after revoke", n)
	}
}

// Review #6: in-flight pushes per link are capped (slow receivers can't pile up goroutines).
func TestPushCapsInFlight(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	p := NewPusher(true)
	dropped := 0
	p.OnDrop = func(Link) { dropped++ }
	l := Link{ID: "x", Token: "tok", Callback: srv.URL}
	for i := 0; i < MaxInFlight+5; i++ {
		p.Push(l, []byte(`{}`))
	}
	if dropped != 5 {
		t.Fatalf("dropped %d, want 5", dropped)
	}
}
