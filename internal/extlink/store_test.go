package extlink

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
)

var t0 = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func TestCreateAndResolve(t *testing.T) {
	s := NewStore()
	l := s.Create("0.5", "chatgpt-sam", 30*24*time.Hour, t0)
	if l.Target != "0.5" || l.Label != "chatgpt-sam" || len(l.Token) != 64 || l.ID == "" {
		t.Fatalf("bad link %+v", l)
	}
	if l.Addr() != addr.Address("ext:"+l.ID) || !IsExt(l.Addr()) || IDOf(l.Addr()) != l.ID {
		t.Fatalf("addr helpers wrong: %s", l.Addr())
	}
	got, ok := s.Resolve(l.Token, t0.Add(29*24*time.Hour))
	if !ok || got.ID != l.ID {
		t.Fatal("live link did not resolve")
	}
	if _, ok := s.Resolve(l.Token, t0.Add(30*24*time.Hour+time.Second)); ok {
		t.Fatal("expired link resolved")
	}
	if _, ok := s.Resolve("nope", t0); ok {
		t.Fatal("unknown token resolved")
	}
}

func TestNeverExpires(t *testing.T) {
	s := NewStore()
	l := s.Create("0.5", "x", 0, t0)
	if !l.Expires.IsZero() {
		t.Fatal("ttl 0 must mean never")
	}
	if _, ok := s.Resolve(l.Token, t0.Add(100*365*24*time.Hour)); !ok {
		t.Fatal("never-expiring link stopped resolving")
	}
}

func TestRevoke(t *testing.T) {
	s := NewStore()
	l := s.Create("0.5", "x", time.Hour, t0)
	v := s.Version()
	if !s.Revoke(l.ID) || s.Version() == v {
		t.Fatal("revoke failed or did not bump version")
	}
	if _, ok := s.Resolve(l.Token, t0); ok {
		t.Fatal("revoked link resolved")
	}
	if len(s.ForTarget("0.5")) != 0 {
		t.Fatal("revoked link still listed")
	}
}

func TestLinksPersistAcrossReload(t *testing.T) {
	p := filepath.Join(t.TempDir(), "extlinks.json")
	s := NewStore()
	l := s.Create("0.5", "x", 0, t0)
	if !s.SetCallback(l.ID, "https://example.com/hook") {
		t.Fatal("set callback")
	}
	if err := s.Save(p); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	s2 := NewStore()
	if err := s2.Load(p); err != nil {
		t.Fatal(err)
	}
	got, ok := s2.Resolve(l.Token, t0)
	if !ok || got.Callback != "https://example.com/hook" || got.Target != "0.5" {
		t.Fatalf("reload lost link: %+v %v", got, ok)
	}
	if err := NewStore().Load(filepath.Join(t.TempDir(), "missing.json")); err != nil {
		t.Fatal("missing file must load as empty")
	}
}
