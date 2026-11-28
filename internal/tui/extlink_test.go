package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
	"github.com/Sentinal-Glimpass/bubbles/internal/extlink"
)

func keys(m Model, ks ...tea.KeyMsg) Model {
	for _, k := range ks {
		nm, _ := m.Update(k)
		m = nm.(Model)
	}
	return m
}

func runes(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

// L on a bubble opens the external-link dialog: label, expiry picker
// (1 day / 7 days / 30 days default / never), enter mints a link for THAT
// bubble and shows its URL; r revokes the highlighted link.
func TestExternalLinkDialog(t *testing.T) {
	k := newKernelWith(t, "worker")
	k.ExtLinks = extlink.NewStore()
	k.WebhookBase = "https://abc.ngrok.app"
	m := expandRoot(New(k))
	m = keys(m, tea.KeyMsg{Type: tea.KeyDown}, runes("L"))
	if !m.linkOpen || m.linkAddr != addr.Address("0.1") {
		t.Fatalf("L did not open the dialog for 0.1 (open=%v addr=%s)", m.linkOpen, m.linkAddr)
	}
	if v := m.View(); !strings.Contains(v, "External link for 0.1") || !strings.Contains(v, "30 days") {
		t.Fatalf("dialog view:\n%s", v)
	}
	// label, then expiry: right from 30 days -> never
	m = keys(m, runes("sam"), tea.KeyMsg{Type: tea.KeyRight})
	if !strings.Contains(m.View(), "never") {
		t.Fatal("right arrow should move expiry to never")
	}
	m = keys(m, tea.KeyMsg{Type: tea.KeyLeft}, tea.KeyMsg{Type: tea.KeyLeft}) // -> 7 days
	m = keys(m, tea.KeyMsg{Type: tea.KeyEnter})
	links := k.ExtLinks.ForTarget("0.1")
	if len(links) != 1 || links[0].Label != "sam" {
		t.Fatalf("links = %+v", links)
	}
	if d := links[0].Expires.Sub(links[0].Created); d != 7*24*time.Hour {
		t.Fatalf("expiry = %v, want 7 days", d)
	}
	if v := m.View(); !strings.Contains(v, "https://abc.ngrok.app/x/"+links[0].Token) {
		t.Fatalf("URL not shown:\n%s", v)
	}
	// second link with defaults (30 days), then revoke the highlighted one
	m = keys(m, tea.KeyMsg{Type: tea.KeyEnter})
	if n := len(k.ExtLinks.ForTarget("0.1")); n != 2 {
		t.Fatalf("want 2 links, got %d", n)
	}
	m = keys(m, tea.KeyMsg{Type: tea.KeyDown}, runes("r"))
	if n := len(k.ExtLinks.ForTarget("0.1")); n != 1 {
		t.Fatalf("revoke: want 1 link left, got %d", n)
	}
	m = keys(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.linkOpen {
		t.Fatal("esc should close the dialog")
	}
}

func TestExternalLinkDialogWarnsLoopback(t *testing.T) {
	k := newKernelWith(t, "worker")
	k.ExtLinks = extlink.NewStore()
	k.WebhookBase = "http://127.0.0.1:3315"
	m := keys(expandRoot(New(k)), tea.KeyMsg{Type: tea.KeyDown}, runes("L"))
	if !strings.Contains(m.View(), "--ngrok") {
		t.Fatalf("no loopback warning:\n%s", m.View())
	}
}
