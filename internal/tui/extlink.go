package tui

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
	"github.com/Sentinal-Glimpass/bubbles/internal/kernel"
)

// External-agent link dialog (key L on a bubble): mint a URL an outside agent
// uses to talk to this bubble, list the live ones, revoke.
//
// Focus is either the label field (typing edits it, ←/→ pick the expiry,
// enter creates) or the list of active links (↓ from the label enters it;
// r revokes the highlighted link; ↑ from its top returns to the label).
type linkDialog struct {
	linkOpen   bool
	linkAddr   addr.Address
	linkLabel  string
	linkTTL    int // index into kernel.ExtLinkTTLs
	linkCursor int // -1 = label focused, else index into the active links
	linkURL    string
	linkErr    string
}

func ttlLabel(d time.Duration) string {
	switch {
	case d == 0:
		return "never"
	case d == 24*time.Hour:
		return "1 day"
	default:
		return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
	}
}

func (m Model) openLink(a addr.Address) Model {
	m.linkOpen, m.linkAddr, m.linkLabel = true, a, ""
	m.linkTTL, m.linkCursor, m.linkURL, m.linkErr = kernel.ExtLinkDefaultTTL, -1, "", ""
	return m
}

// osc52 asks the operator's terminal to put s on the clipboard.
func osc52(s string) tea.Cmd {
	return func() tea.Msg {
		fmt.Fprintf(os.Stdout, "\x1b]52;c;%s\a", base64.StdEncoding.EncodeToString([]byte(s)))
		return nil
	}
}

func (m Model) updateLink(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	links := m.k.ExtLinks.ForTarget(m.linkAddr)
	switch msg.Type {
	case tea.KeyEsc:
		m.linkOpen = false
		return m, nil
	case tea.KeyDown:
		if m.linkCursor < len(links)-1 {
			m.linkCursor++
		}
		return m, nil
	case tea.KeyUp:
		if m.linkCursor >= 0 {
			m.linkCursor--
		}
		return m, nil
	}
	if m.linkCursor >= 0 { // list focused
		if msg.String() == "r" && m.linkCursor < len(links) {
			m.k.RevokeExtLink(links[m.linkCursor].ID)
			if n := len(links) - 1; m.linkCursor >= n {
				m.linkCursor = n - 1
			}
		}
		return m, nil
	}
	switch msg.Type {
	case tea.KeyLeft:
		if m.linkTTL > 0 {
			m.linkTTL--
		}
	case tea.KeyRight:
		if m.linkTTL < len(kernel.ExtLinkTTLs)-1 {
			m.linkTTL++
		}
	case tea.KeyBackspace:
		if r := []rune(m.linkLabel); len(r) > 0 {
			m.linkLabel = string(r[:len(r)-1])
		}
	case tea.KeySpace:
		m.linkLabel += "-"
	case tea.KeyRunes:
		m.linkLabel += string(msg.Runes)
	case tea.KeyEnter:
		l, err := m.k.CreateExtLink(m.linkAddr, m.linkLabel, kernel.ExtLinkTTLs[m.linkTTL])
		if err != nil {
			m.linkErr = err.Error()
			return m, nil
		}
		m.linkURL, m.linkErr = m.k.ExtLinkURL(l), ""
		m.linkLabel, m.linkTTL = "", kernel.ExtLinkDefaultTTL
		return m, osc52(m.linkURL)
	}
	return m, nil
}

func (m Model) linkView() string {
	var b strings.Builder
	name := m.linkAddr.String()
	if bub, ok := m.k.Reg.Get(m.linkAddr); ok && bub.Label() != "" {
		name += " (" + bub.Label() + ")"
	}
	b.WriteString("External link for " + name + "\n")
	cur := "  "
	if m.linkCursor < 0 {
		cur = "> "
	}
	b.WriteString(cur + "label: " + m.linkLabel + "_\n")
	b.WriteString("  expires: ‹ " + ttlLabel(kernel.ExtLinkTTLs[m.linkTTL]) + " ›  (←/→: 1 day · 7 days · 30 days · never)\n")
	if strings.Contains(m.k.WebhookBase, "127.0.0.1") || strings.Contains(m.k.WebhookBase, "localhost") {
		b.WriteString(helpStyle.Render("  ⚠ loopback only — start bubbles with --ngrok to share outside this machine") + "\n")
	}
	if m.linkErr != "" {
		b.WriteString("  error: " + m.linkErr + "\n")
	}
	if m.linkURL != "" {
		b.WriteString("  " + m.linkURL + "  ← copied\n")
	}
	links := m.k.ExtLinks.ForTarget(m.linkAddr)
	if len(links) > 0 {
		b.WriteString("  active links:\n")
		now := time.Now()
		for i, l := range links {
			c := "    "
			if i == m.linkCursor {
				c = "  > "
			}
			exp := "never"
			if !l.Expires.IsZero() {
				exp = "expires " + l.Expires.Local().Format("Jan 2")
				if !l.Live(now) {
					exp = "expired"
				}
			}
			cb := "—"
			if l.Callback != "" {
				cb = "callback ✓"
			}
			b.WriteString(fmt.Sprintf("%s%-16s %-14s %s\n", c, l.Label, exp, cb))
		}
	}
	b.WriteString(helpStyle.Render("  [enter] create · ↓ links, [r] revoke · [esc] close · docs/EXTERNAL-AGENTS.md") + "\n")
	return b.String()
}
