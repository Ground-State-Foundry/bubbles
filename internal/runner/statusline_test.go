package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
)

// Every bubble's claude shows "<address> <name>" in its status line, right
// above the permission-mode footer, so the operator always knows which bubble
// they are typing into. A name is shell-quoted so it prints verbatim.
func TestSettingsShowBubbleNameInStatusLine(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no user statusLine of their own
	r := &LocalRunner{SessionFile: func(addr.Address) string { return "/tmp/sf" }}
	p := r.writeSettings("0.14", "tump'in $(boom)")
	defer os.Remove(p)
	var cfg struct {
		StatusLine struct {
			Type, Command string
		} `json:"statusLine"`
	}
	b, _ := os.ReadFile(p)
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.StatusLine.Type != "command" {
		t.Fatalf("no statusLine in settings: %s", b)
	}
	out, err := exec.Command("sh", "-c", cfg.StatusLine.Command).Output()
	if err != nil || string(out) != "0.14 tump'in $(boom)\n" {
		t.Fatalf("status line printed %q (%v)", out, err)
	}
}

// An operator's own statusLine in ~/.claude/settings.json wins: bubbles' per-
// launch --settings would otherwise silently replace it.
func TestSettingsKeepOperatorsOwnStatusLine(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".claude", "settings.json"),
		[]byte(`{"statusLine":{"type":"command","command":"mine"}}`), 0o644)
	r := &LocalRunner{SessionFile: func(addr.Address) string { return "/tmp/sf" }}
	p := r.writeSettings("0.14", "tumpin")
	defer os.Remove(p)
	b, _ := os.ReadFile(p)
	var cfg map[string]any
	_ = json.Unmarshal(b, &cfg)
	if _, ok := cfg["statusLine"]; ok {
		t.Fatalf("overrode the operator's own statusLine: %s", b)
	}
}
