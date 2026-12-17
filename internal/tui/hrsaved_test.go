package tui

import (
	"strings"
	"testing"
	"time"
)

// The weekly rows carry headroom's share of usage saved, and the HEADROOM
// block states it as a percent of weekly usage — never dollars.
func TestUsageRowsShowHeadroomShareOfWeek(t *testing.T) {
	c := ClaudeUsage{OK: true, Windows: []UsageWindow{
		{Label: "daily usage", Pct: 10, ResetsAt: time.Now().Add(time.Hour)},
		{Label: "weekly usage", Pct: 62, ResetsAt: time.Now().Add(48 * time.Hour), HRSaved: 3.7, HRKnown: true},
		{Label: "Fable usage", Pct: 30, ResetsAt: time.Now().Add(48 * time.Hour), HRSaved: 2.3, HRKnown: true},
	}}
	rows := strings.Join(claudeUsageRows(c), "\n")
	if !strings.Contains(rows, "-3.7%") || !strings.Contains(rows, "-2.3%") {
		t.Fatalf("weekly rows lack the saving:\n%s", rows)
	}
	if strings.Count(rows, " hr") != 2 {
		t.Fatalf("daily row must not claim a saving:\n%s", rows)
	}
	hr := strings.Join(headroomRows(Headroom{On: true, Ready: true, SavedUSD: 52}, c), "\n")
	if !strings.Contains(hr, "3.7% of weekly usage") || strings.Contains(hr, "$") {
		t.Fatalf("headroom block = %q", hr)
	}
	if hr := strings.Join(headroomRows(Headroom{On: true, Ready: true}, ClaudeUsage{}), "\n"); !strings.Contains(hr, "no data yet") {
		t.Fatalf("no-data block = %q", hr)
	}
}
