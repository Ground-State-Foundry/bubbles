// Package tui is the Bubbletea zoomable fleet tree: a live list of bubbles with
// status, blink pings from workers, and dive-in selection.
package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
	"github.com/Sentinal-Glimpass/bubbles/internal/kernel"
	"github.com/Sentinal-Glimpass/bubbles/internal/registry"
	"github.com/Sentinal-Glimpass/bubbles/internal/runner"
	tea "github.com/charmbracelet/bubbletea"
)

// PingMsg is delivered (via tea.Program.Send) when a worker sends root a message.
type PingMsg struct {
	From    addr.Address
	Subject string
}

// UsageRow is one bubble's live resource use for the dashboard panel.
type UsageRow struct {
	Name string
	Mem  uint64  // resident bytes
	CPU  float64 // percent of one core
}

// UsageMsg is pushed periodically by the app's resource sampler and rendered in
// the top-right dashboard panel.
type UsageMsg struct {
	TotalMem uint64
	TotalCPU float64 // summed percent across live sessions
	Hot      int     // number of live sessions
	Top      []UsageRow
}

// UsageWindow is one Claude usage limit: a label, a percent used, its severity,
// and when it resets.
type UsageWindow struct {
	Label    string
	Pct      int
	Sev      string // normal | warning | high | critical
	ResetsAt time.Time
	// HRSaved is the share of this window's usage that headroom's compression
	// saved, in percent; HRKnown is false when it isn't measured (headroom off,
	// not a weekly window, no data yet).
	HRSaved float64
	HRKnown bool
}

// ClaudeUsage is the account's Claude subscription usage (what `/usage` shows):
// the rolling 5-hour window, the weekly window, and the per-model (e.g. Fable)
// weekly window — each its own row in the dashboard.
type ClaudeUsage struct {
	OK      bool
	Windows []UsageWindow
}

// ClaudeUsageMsg is pushed by the usage poller into the dashboard panel.
type ClaudeUsageMsg ClaudeUsage

// Headroom is the token-compression proxy's state for the dashboard: whether
// it's enabled, whether the proxy is answering, and the cumulative token savings.
type Headroom struct {
	On          bool
	Ready       bool    // proxy /stats is reachable
	SavingsPct  float64 // cumulative COST savings % (cache alignment + compression)
	SavedUSD    float64 // dollars saved (cache + compression)
	TokensSaved int64   // tokens removed by compression
}

// HeadroomMsg is pushed by the headroom stats poller into the dashboard panel.
type HeadroomMsg Headroom

// FleetHealth is the cost/health summary shown in the dashboard's FLEET block,
// fed from the costmeter, the stuck detector, the kernel's crash-loop state and
// the check registry via the existing resource sampler (no new poller).
//
// The Phase 4 health counts are POINTERS on purpose. Their sources can each be
// absent — the stuck scan may not have completed a sweep yet, the context gauge
// may not have measured anything, there may be no check registry attached — and
// a zero would then read as "verified healthy" when it means "not measured".
// nil is the only honest encoding of that difference, and it is unforgeable:
// a producer that has nothing to say cannot accidentally say "0". Use Measured
// to fill one in.
type FleetHealth struct {
	Hot        int // live sessions
	Total      int // all bubbles
	Suppressed int // notices suppressed (INV-1 rate limiting)
	Capped     int // notices capped (INV-1 flood ceiling actively firing)
	Inlined    int // deliveries made inline (vs via tool)
	Backlog    int // total unread messages across the fleet

	Stuck         *int // hot bubbles sitting wedged on unconsumed mail
	CrashLooping  *int // bubbles in relaunch backoff (or given up on)
	OverContext   *int // bubbles past the context-compaction threshold
	FailingChecks *int // registered checks whose last run failed or panicked
	WedgedChecks  *int // registered checks running far past their own interval

	UpdateReady   bool   // a newer binary has been installed than the daemon is running (restart to apply)
	ModelOverride string // the operator's fleet-wide `bubbles --model` override ("" = each bubble's own)
}

// Measured wraps a count that really was measured, for FleetHealth's optional
// fields. Its whole job is to make "0 because I looked" impossible to confuse
// with "0 because nobody looked".
func Measured(n int) *int { return &n }

// FleetHealthMsg is pushed by the existing resource sampler into the dashboard.
type FleetHealthMsg FleetHealth

type blinkTickMsg struct{}

// Model is the fleet tree.
type Model struct {
	k        *kernel.Kernel
	BaseDir  string               // dir where `bubbles` was launched; bubble folders are downstream of it
	Marks    map[int]addr.Address // shared number-slots: digit binds (if free) or jumps (if bound)
	AllowAll *bool                // shared permission toggle (Ctrl+P): true => --dangerously-skip-permissions

	rows             []fleetRow
	cursor           int
	pings            map[addr.Address]string
	blinkOn          bool
	expanded         map[addr.Address]bool // which tree nodes show their children (root open by default)
	groupExpanded    map[string]bool       // which group nodes show their members
	sectionCollapsed map[string]bool       // bottom sections (task/off) that are collapsed (default expanded)
	markSet          bool                  // armed by `m`: next digit (re)assigns the cursor bubble to that slot

	spawnStage     int          // 0 = none, 1 = persona, 2 = folder, 3 = options (model + grant)
	pendingParent  addr.Address // bubble the new one is created under
	pendingPersona string
	pendingDir     string // folder chosen in stage 2, used at stage 3
	input          string
	folderChoices  []folderChoice
	folderCursor   int
	spawnModel     string // chosen model alias (sonnet/opus/fable)
	spawnGrant     bool   // grant the new bubble the spawn ability (depth 1)

	introStage int                   // 0 = none, 1 = selecting members
	introSet   map[addr.Address]bool // bubbles chosen for a group introduction

	groupStage   int                   // 0 = none, 1 = select members, 2 = name, 3 = options
	groupSet     map[addr.Address]bool // members chosen for a new group
	groupName    string
	groupIntro   bool // option: introduce all members on create
	groupSession bool // option: attach a coordinator session
	groupDel     bool // delete-a-group picker is open
	groupDelCur  int
	groupDelName string // group chosen for deletion, pending the "members too?" question
	groupDelAsk  bool   // the "also delete member bubbles?" confirmation is showing

	delBubble addr.Address // bubble pending a delete confirmation ("" = none)

	editing     bool         // bubble settings editor open
	editAddr    addr.Address // bubble being edited
	editField   int          // 0 persona, 1 model, 2 grant
	editPersona string
	editModel   string
	editGrant   bool

	linkDialog // external-agent link dialog (key L), see extlink.go

	groupEdit     bool   // group-membership editor open
	groupEditName string // group being edited

	// OnPersist, if set, is called (on the tea goroutine, so it's race-free with
	// marks) whenever the registry changes, to save the fleet promptly — this is
	// what makes agent-driven spawn/edit/delete survive a daemon restart.
	OnPersist func()
	lastVer   int64 // last registry version we persisted at

	width    int         // terminal width (from WindowSizeMsg), for the top-right panel
	usage    UsageMsg    // latest resource snapshot from the sampler
	claude   ClaudeUsage // latest Claude subscription usage (/usage)
	headroom Headroom    // token-compression proxy state (/stats)
	health   FleetHealth // latest cost/health summary from the costmeter
	Flash    string      // transient notice (e.g. a failed dive), shown until the next key

	// Selected is set to the address the user dived into, then the program
	// quits so the caller (cmd/bubbles) can hand over the terminal.
	Selected addr.Address
	quitting bool
}

// fleetRow is one line in the fleet view: a tree bubble, a group header, or a
// member listed under an expanded group.
type fleetRow struct {
	addr   addr.Address // bubble address; "" only for a group/section header
	group  string       // group name (header rows, and member rows for context)
	header bool         // true => a group node (expandable, sibling of root)
	depth  int          // indent

	// Bottom sections. sectionHead names a section divider row (no addr);
	// section tags a member row so the view renders it plainly (no tree toggle
	// or child count): "task" for a live verifier bubble, "off" for a
	// deactivated bubble.
	sectionHead string
	section     string       // "task" | "off" — tags header + member rows of a bottom section
	task        string       // for section=="task" rows: the task id
	taskFrom    addr.Address // task assigner (for the "who → whom" bracket)
	taskTo      addr.Address // task worker
}

// New builds a Model over a kernel. Root starts collapsed (minimized) and sits
// at the bottom, below the groups; expand it with → to reveal the fleet.
func New(k *kernel.Kernel) Model {
	m := Model{
		k:                k,
		pings:            map[addr.Address]string{},
		expanded:         map[addr.Address]bool{}, // root collapsed by default
		groupExpanded:    map[string]bool{},
		sectionCollapsed: map[string]bool{},
		lastVer:          k.Reg.Version(), // don't trigger a spurious save on the first tick
	}
	m.rows = m.fleetRows()
	return m
}

// Refreshed returns m ready to re-run after a dive or detach: rows rebuilt and
// selection/quit cleared, but the VIEW state (which nodes are expanded, group
// expansion, and the cursor position) preserved — so coming back from a bubble
// lands exactly where you left, not in the collapsed default. The cursor is
// clamped in case rows shrank (e.g. a bubble was deleted) while diving.
func (m Model) Refreshed() Model {
	m.Selected = ""
	m.quitting = false
	m.rows = m.fleetRows()
	if m.cursor >= len(m.rows) {
		m.cursor = len(m.rows) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	return m
}

// fleetRows builds the full row list: each group as an expandable node at the
// top, then the location tree (root) at the bottom, minimized by default.
func (m Model) fleetRows() []fleetRow {
	sessions := map[addr.Address]bool{} // group coordinator sessions live under their group, not the tree
	for _, g := range m.k.Groups.All() {
		if g.Session != "" {
			sessions[g.Session] = true
		}
	}
	// Task verifier bubbles are hidden from the tree — they belong to their own
	// bottom section and vanish when the kernel reaps them on task completion.
	active := m.k.Tasks.Active()
	hidden := map[addr.Address]bool{}
	for a := range sessions {
		hidden[a] = true
	}
	for _, t := range active {
		hidden[addr.Address(t.Verifier)] = true
	}
	// Deactivated bubbles are pulled out of the tree entirely into a bottom
	// section, so root's view isn't cluttered by parked agents.
	var offline []addr.Address
	for _, b := range m.k.Reg.All() {
		if b.Disabled {
			hidden[b.Addr] = true
			offline = append(offline, b.Addr)
		}
	}
	sort.Slice(offline, func(i, j int) bool { return offline[i] < offline[j] })

	var out []fleetRow
	for _, g := range m.k.Groups.All() { // groups on top, outside the main root
		out = append(out, fleetRow{group: g.Name, header: true})
		if m.groupExpanded[g.Name] {
			for _, mem := range g.Members { // the coordinator session is reached via Enter on the group node
				out = append(out, fleetRow{addr: mem, group: g.Name, depth: 1})
			}
		}
	}
	for _, a := range buildVisibleRows(m.k.Reg, m.expanded, hidden) { // root subtree, pruned of hidden subtrees
		out = append(out, fleetRow{addr: a, depth: strings.Count(string(a), ".")})
	}

	// Bottom sections: live task verifiers, then deactivated agents. Both are
	// collapsible (default expanded); the header row toggles with →/←/enter.
	if len(active) > 0 {
		out = append(out, fleetRow{sectionHead: fmt.Sprintf("TASKS · %d verifying", len(active)), section: "task"})
		if !m.sectionCollapsed["task"] {
			for _, t := range active {
				out = append(out, fleetRow{addr: addr.Address(t.Verifier), section: "task", task: t.ID,
					taskFrom: t.Assigner, taskTo: t.Worker, depth: 1})
			}
		}
	}
	if len(offline) > 0 {
		out = append(out, fleetRow{sectionHead: fmt.Sprintf("DEACTIVATED · %d", len(offline)), section: "off"})
		if !m.sectionCollapsed["off"] {
			for _, a := range offline {
				out = append(out, fleetRow{addr: a, section: "off", depth: 1})
			}
		}
	}
	return out
}

// bindSlot binds a to a number slot, ensuring it has at most one slot (clears it
// from any other slot first, so the displayed [N] can't flicker).
func bindSlot(marks map[int]addr.Address, slot int, a addr.Address) {
	for s, x := range marks {
		if x == a && s != slot {
			delete(marks, s)
		}
	}
	marks[slot] = a
}

func (m Model) curRow() fleetRow {
	if m.cursor >= 0 && m.cursor < len(m.rows) {
		return m.rows[m.cursor]
	}
	return fleetRow{}
}

func (m Model) curAddr() addr.Address { return m.curRow().addr }

// step advances the cursor by dir (±1) with wrap. Every row (including section
// headers, which are selectable so they can be collapsed) is a valid stop.
func (m Model) step(dir int) int {
	n := len(m.rows)
	if n == 0 {
		return 0
	}
	return (m.cursor + dir + n) % n
}

func (m Model) Init() tea.Cmd { return blinkTick() }

func blinkTick() tea.Cmd {
	return tea.Tick(500*time.Millisecond, func(time.Time) tea.Msg { return blinkTickMsg{} })
}

// buildRows returns addresses in depth-first tree order, children sorted. A
// node's children are included only if the node is expanded.
func buildRows(reg *registry.Registry, expanded map[addr.Address]bool) []addr.Address {
	var out []addr.Address
	var walk func(a addr.Address)
	walk = func(a addr.Address) {
		out = append(out, a)
		if !expanded[a] {
			return
		}
		ch := reg.Children(a)
		sort.Slice(ch, func(i, j int) bool { return ch[i].Addr < ch[j].Addr })
		for _, c := range ch {
			walk(c.Addr)
		}
	}
	walk(addr.Root)
	return out
}

// buildVisibleRows is buildRows pruned of hidden subtrees: a hidden node (group
// session, task verifier, or deactivated bubble) and everything under it is
// omitted from the tree, so those bubbles show only in their own sections. Root
// itself is never hidden.
func buildVisibleRows(reg *registry.Registry, expanded map[addr.Address]bool, hidden map[addr.Address]bool) []addr.Address {
	var out []addr.Address
	var walk func(a addr.Address)
	walk = func(a addr.Address) {
		if hidden[a] && !a.IsRoot() {
			return
		}
		out = append(out, a)
		if !expanded[a] {
			return
		}
		ch := reg.Children(a)
		sort.Slice(ch, func(i, j int) bool { return ch[i].Addr < ch[j].Addr })
		for _, c := range ch {
			walk(c.Addr)
		}
	}
	walk(addr.Root)
	return out
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case blinkTickMsg:
		m.blinkOn = !m.blinkOn
		// Refresh rows so fleet changes made by AGENTS (spawn/edit/delete of
		// sub-bubbles over IPC) appear live, not only after a keypress.
		m.rows = m.fleetRows()
		if m.cursor >= len(m.rows) {
			m.cursor = len(m.rows) - 1
		}
		if m.cursor < 0 {
			m.cursor = 0
		}
		// Persist promptly if the fleet structure changed (agent spawn/edit/delete).
		// Runs on this (tea) goroutine, which owns marks -> no data race with saves.
		if m.OnPersist != nil {
			if v := m.k.Reg.Version(); v != m.lastVer {
				m.lastVer = v
				m.OnPersist()
			}
		}
		return m, blinkTick()
	case tea.WindowSizeMsg:
		m.width = msg.Width
		// Repaint from blank: the renderer only rewrites changed lines, so
		// text from the old width would otherwise linger after a resize.
		return m, tea.ClearScreen
	case UsageMsg:
		m.usage = msg
		return m, nil
	case ClaudeUsageMsg:
		m.claude = ClaudeUsage(msg)
		return m, nil
	case HeadroomMsg:
		m.headroom = Headroom(msg)
		return m, nil
	case FleetHealthMsg:
		m.health = FleetHealth(msg)
		return m, nil
	case PingMsg:
		m.pings[msg.From] = msg.Subject
		return m, nil
	case tea.KeyMsg:
		if m.spawnStage > 0 {
			return m.updateSpawning(msg)
		}
		return m.updateNormal(msg)
	}
	return m, nil
}

func (m Model) updateNormal(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.Flash = "" // any key dismisses a transient notice
	if m.introStage > 0 {
		return m.updateIntroducing(msg)
	}
	if m.groupStage > 0 {
		return m.updateGrouping(msg)
	}
	if m.groupDel {
		return m.updateGroupDelete(msg)
	}
	if m.delBubble != "" {
		return m.updateBubbleDelete(msg)
	}
	if m.editing {
		return m.updateEditBubble(msg)
	}
	if m.groupEdit {
		return m.updateGroupEdit(msg)
	}
	if m.linkOpen {
		return m.updateLink(msg)
	}
	// digits: jump to a bound slot / bind a free one, or (re)assign when armed with `m`
	if len(msg.Runes) == 1 && msg.Runes[0] >= '0' && msg.Runes[0] <= '9' {
		return m.handleDigit(int(msg.Runes[0] - '0'))
	}
	if msg.String() != "m" {
		m.markSet = false // any other key cancels a pending set
	}
	switch msg.String() {
	case "q", "ctrl+c":
		m.quitting = true
		return m, tea.Quit
	case "up", "k": // cyclable: wraps to the bottom at the top
		m.cursor = m.step(-1)
	case "down", "j": // cyclable: wraps to the top at the bottom
		m.cursor = m.step(1)
	case "right", "l": // expand the highlighted node (tree bubble or group)
		r := m.curRow()
		if r.sectionHead != "" {
			delete(m.sectionCollapsed, r.section) // expand the bottom section
			m.rows = m.fleetRows()
		} else if r.header {
			m.groupExpanded[r.group] = true
			m.rows = m.fleetRows()
		} else if a := r.addr; a != "" && !m.expanded[a] && len(m.k.Reg.Children(a)) > 0 {
			m.expanded[a] = true
			m.rows = m.fleetRows()
		}
	case "left", "h": // collapse the node, or hop to its parent
		r := m.curRow()
		if r.sectionHead != "" {
			m.sectionCollapsed[r.section] = true // collapse the bottom section
			m.rows = m.fleetRows()
		} else if r.header {
			delete(m.groupExpanded, r.group)
			m.rows = m.fleetRows()
		} else if a := r.addr; a != "" {
			if m.expanded[a] && len(m.k.Reg.Children(a)) > 0 {
				delete(m.expanded, a)
				m.rows = m.fleetRows()
			} else if p, ok := a.Parent(); ok {
				for i, rr := range m.rows {
					if rr.addr == p && !rr.header {
						m.cursor = i
						break
					}
				}
			}
		}
		if m.cursor >= len(m.rows) {
			m.cursor = len(m.rows) - 1
		}
	case "enter":
		r := m.curRow()
		if r.sectionHead != "" { // a bottom-section header: toggle collapse
			m.sectionCollapsed[r.section] = !m.sectionCollapsed[r.section]
			m.rows = m.fleetRows()
		} else if r.header { // a group node: dive its session if any, else toggle it open
			if g, ok := m.k.Groups.Get(r.group); ok && g.Session != "" {
				m.Selected = g.Session
				return m, tea.Quit
			}
			m.groupExpanded[r.group] = !m.groupExpanded[r.group]
			m.rows = m.fleetRows()
		} else if a := r.addr; a != "" {
			if b, ok := m.k.Reg.Get(a); ok && b.Disabled {
				m.Flash = a.String() + " is disabled — press x to enable it"
				return m, nil
			}
			if a.IsRoot() {
				_ = m.k.StartRoot(m.BaseDir) // launch root's own session, then dive in
			} else {
				delete(m.pings, a) // visiting clears the ping
			}
			m.Selected = a
			return m, tea.Quit
		}
	case "ctrl+p":
		if m.AllowAll != nil {
			*m.AllowAll = !*m.AllowAll // toggle permission mode for future spawns
		}
	case "n":
		a := m.curAddr()
		if a == "" {
			a = addr.Root // on a group header: spawn under root
		}
		m.spawnStage, m.input, m.pendingParent = 1, "", a
		m.spawnModel, m.spawnGrant = "sonnet", false // picker default for new bubbles
	case "m":
		m.markSet = true // arm: next digit (re)assigns the highlighted bubble
	case "i":
		if len(m.k.Reg.All()) > 2 { // need at least two non-root bubbles
			m.introStage = 1
			m.introSet = map[addr.Address]bool{}
		}
	case "g":
		if len(m.k.Reg.All()) > 1 { // at least one non-root bubble
			m.groupStage, m.groupSet, m.groupName = 1, map[addr.Address]bool{}, ""
			m.groupIntro, m.groupSession = false, false
		}
	case "G":
		if len(m.k.Groups.All()) > 0 {
			m.groupDel, m.groupDelCur = true, 0
			m.groupDelName, m.groupDelAsk = "", false
		}
	case "d": // delete the highlighted bubble (and its subtree) after a confirm
		if a := m.curAddr(); a != "" && !a.IsRoot() {
			m.delBubble = a
		}
	case "x": // toggle disabled: park/un-park the highlighted bubble
		if a := m.curAddr(); a != "" && !a.IsRoot() {
			if b, ok := m.k.Reg.Get(a); ok {
				m.k.SetEnabled(a, b.Disabled) // currently disabled -> enable; else disable
			}
			m.rows = m.fleetRows()
		}
	case "L": // external-agent link for the highlighted bubble
		if a := m.curAddr(); a != "" && !a.IsRoot() && m.k.ExtLinks != nil {
			m = m.openLink(a)
		}
	case "w": // toggle always-on receiver: kept hot, every message urgent (never miss mail)
		if a := m.curAddr(); a != "" && !a.IsRoot() {
			if b, ok := m.k.Reg.Get(a); ok {
				m.k.Reg.SetAlwaysOn(a, !b.AlwaysOn)
				if !b.AlwaysOn {
					m.k.EnsureAlive(a) // just marked on -> launch it now so it's hot
				}
				if m.OnPersist != nil {
					m.OnPersist()
				}
			}
			m.rows = m.fleetRows()
		}
	case "e": // edit: a group's membership (on a header) or a bubble's settings
		r := m.curRow()
		if r.header {
			m.groupEdit, m.groupEditName = true, r.group
		} else if a := r.addr; a != "" && !a.IsRoot() {
			if b, ok := m.k.Reg.Get(a); ok {
				m.editing, m.editAddr, m.editField = true, a, 0
				m.editPersona, m.editModel, m.editGrant = b.Label(), b.Model, m.k.Caps.CanSpawn(a)
				if m.editModel == "" {
					m.editModel = spawnModels[0] // picker default when no model is set
				}
			}
		}
	}
	return m, nil
}

// updateEditBubble is the bubble settings editor: ↑/↓ move between fields
// (persona / model / spawn grant), edit the focused field, enter saves.
func (m Model) updateEditBubble(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.editing = false
		return m, nil
	case "enter":
		prevGrant := m.k.Caps.CanSpawn(m.editAddr)
		prevModel := ""
		if b, ok := m.k.Reg.Get(m.editAddr); ok {
			prevModel = b.Model
		}
		if p := strings.TrimSpace(m.editPersona); p != "" {
			m.k.Reg.SetName(m.editAddr, p)
		}
		m.k.Reg.SetModel(m.editAddr, m.editModel)
		if m.editGrant {
			m.k.Caps.GrantSpawnDepth(m.editAddr, 1)
		} else {
			m.k.Caps.GrantSpawnDepth(m.editAddr, 0)
		}
		// The spawn tools and the model are baked in at launch, so a live session
		// keeps its old set until relaunched. If either changed, bounce that one
		// session (async, so the UI doesn't stall) — it resumes with the change.
		modelChanged := m.editModel != prevModel && !(prevModel == "" && m.editModel == runner.DefaultModel)
		if m.editGrant != prevGrant || modelChanged {
			go m.k.RelaunchSession(m.editAddr)
		}
		m.editing = false
		m.rows = m.fleetRows()
		return m, nil
	case "up":
		m.editField = (m.editField + 2) % 3
		return m, nil
	case "down":
		m.editField = (m.editField + 1) % 3
		return m, nil
	}
	switch m.editField {
	case 0: // persona
		if msg.String() == "backspace" {
			if len(m.editPersona) > 0 {
				m.editPersona = m.editPersona[:len(m.editPersona)-1]
			}
		} else if len(msg.Runes) > 0 {
			m.editPersona += string(msg.Runes)
		}
	case 1: // model
		switch msg.String() {
		case "left":
			m.editModel = cycleModel(m.editModel, -1)
		case "right":
			m.editModel = cycleModel(m.editModel, +1)
		}
	case 2: // spawn grant
		switch msg.String() {
		case "left", "right", " ", "s":
			m.editGrant = !m.editGrant
		}
	}
	return m, nil
}

// inEditGroup reports whether a is a member of the group being edited.
func (m Model) inEditGroup(a addr.Address) bool {
	g, ok := m.k.Groups.Get(m.groupEditName)
	if !ok {
		return false
	}
	for _, mem := range g.Members {
		if mem == a {
			return true
		}
	}
	return false
}

// updateGroupEdit toggles bubbles in/out of a group: navigate the fleet and
// press enter on a bubble to add or remove it.
func (m Model) updateGroupEdit(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.groupEdit, m.groupEditName = false, ""
	case "up", "k":
		if n := len(m.rows); n > 0 {
			m.cursor = (m.cursor - 1 + n) % n
		}
	case "down", "j":
		if n := len(m.rows); n > 0 {
			m.cursor = (m.cursor + 1) % n
		}
	case "enter":
		a := m.curAddr()
		if a == "" || a.IsRoot() {
			return m, nil
		}
		if m.inEditGroup(a) {
			m.k.Groups.RemoveMember(m.groupEditName, a)
		} else {
			m.k.Groups.AddMember(m.groupEditName, a)
		}
		m.rows = m.fleetRows() // member counts update
	}
	return m, nil
}

// updateBubbleDelete handles the confirm prompt for deleting a bubble subtree.
func (m Model) updateBubbleDelete(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "enter":
		for _, r := range m.k.DeleteBubble(m.delBubble) {
			for s, a := range m.Marks { // clear number-slots pointing at removed bubbles
				if a == r {
					delete(m.Marks, s)
				}
			}
		}
		m.delBubble = ""
		m.rows = m.fleetRows()
		if m.cursor >= len(m.rows) {
			m.cursor = len(m.rows) - 1
		}
	case "n", "esc":
		m.delBubble = ""
	}
	return m, nil
}

// updateGrouping runs the 3-step group creator: pick members (✓), name it, then
// toggle options and create.
func (m Model) updateGrouping(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch m.groupStage {
	case 1: // select members
		switch msg.String() {
		case "esc":
			return m.clearGroup(), nil
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(m.rows)-1 {
				m.cursor++
			}
		case "enter":
			sel := m.curAddr()
			if sel == "" || sel.IsRoot() {
				return m, nil
			}
			if m.groupSet[sel] { // second enter on a ✓ -> go to naming
				m.groupStage = 2
			} else {
				m.groupSet[sel] = true
			}
		}
	case 2: // name
		switch msg.String() {
		case "esc":
			return m.clearGroup(), nil
		case "enter":
			if strings.TrimSpace(m.groupName) != "" {
				m.groupStage = 3
			}
		case "backspace":
			if len(m.groupName) > 0 {
				m.groupName = m.groupName[:len(m.groupName)-1]
			}
		default:
			if len(msg.Runes) > 0 {
				m.groupName += string(msg.Runes)
			}
		}
	case 3: // options + create
		switch msg.String() {
		case "esc":
			return m.clearGroup(), nil
		case "i":
			m.groupIntro = !m.groupIntro
		case "s":
			m.groupSession = !m.groupSession
		case "enter":
			name := strings.TrimSpace(m.groupName)
			var members []addr.Address
			for a := range m.groupSet {
				members = append(members, a)
			}
			m.k.CreateGroup(name, members, m.groupIntro)
			if m.groupSession {
				dir := filepath.Join(m.BaseDir, ".bubbles", "groups", name) // its own (gitignored) folder
				_ = os.MkdirAll(dir, 0o755)
				_, _ = m.k.AttachGroupSession(name, dir, runner.SpawnOpts{Persona: "#" + name})
			}
			m.rows = m.fleetRows()
			return m.clearGroup(), nil
		}
	}
	return m, nil
}

func (m Model) updateGroupDelete(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	gs := m.k.Groups.All()
	if m.groupDelAsk { // "also delete the member bubbles?" step
		switch msg.String() {
		case "y":
			m.k.DeleteGroup(m.groupDelName, true)
		case "n":
			m.k.DeleteGroup(m.groupDelName, false)
		case "esc":
			m.groupDelAsk, m.groupDel = false, false
			return m, nil
		default:
			return m, nil
		}
		m.groupDelAsk, m.groupDel = false, false
		m.rows = m.fleetRows()
		if m.cursor >= len(m.rows) {
			m.cursor = len(m.rows) - 1
		}
		return m, nil
	}
	switch msg.String() {
	case "esc":
		m.groupDel = false
	case "up", "k":
		if m.groupDelCur > 0 {
			m.groupDelCur--
		}
	case "down", "j":
		if m.groupDelCur < len(gs)-1 {
			m.groupDelCur++
		}
	case "enter", "d", "x":
		if m.groupDelCur < len(gs) {
			g := gs[m.groupDelCur]
			if len(g.Members) > 0 { // ask whether to delete the members too
				m.groupDelName, m.groupDelAsk = g.Name, true
			} else {
				m.k.DeleteGroup(g.Name, false)
				m.groupDel = false
				m.rows = m.fleetRows()
			}
		} else {
			m.groupDel = false
		}
	}
	return m, nil
}

func (m Model) clearGroup() Model {
	m.groupStage, m.groupSet, m.groupName = 0, nil, ""
	m.groupIntro, m.groupSession = false, false
	return m
}

func (m Model) handleDigit(slot int) (tea.Model, tea.Cmd) {
	if m.markSet { // `m` then digit: (re)assign, overwriting any existing binding
		m.markSet = false
		if cur := m.curAddr(); cur != "" && !cur.IsRoot() {
			if m.Marks == nil {
				m.Marks = map[int]addr.Address{}
			}
			bindSlot(m.Marks, slot, cur)
		}
		return m, nil
	}
	return m.handleMark(slot)
}

func (m Model) handleMark(slot int) (tea.Model, tea.Cmd) {
	if dest, ok := m.Marks[slot]; ok && dest != "" {
		if !dest.IsRoot() {
			m.Selected = dest // jump: dive into the bound bubble
			return m, tea.Quit
		}
		return m, nil
	}
	cur := m.curAddr()
	if cur != "" && !cur.IsRoot() {
		if m.Marks == nil {
			m.Marks = map[int]addr.Address{}
		}
		bindSlot(m.Marks, slot, cur) // bind the highlighted bubble (one slot per bubble)
	}
	return m, nil
}

// updateIntroducing handles the group picker: enter adds the highlighted bubble
// to the set (✓); enter again on an already-selected bubble finalizes, making
// every member a mutual contact of every other. Root is skipped.
func (m Model) updateIntroducing(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.introStage, m.introSet = 0, nil
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor < len(m.rows)-1 {
			m.cursor++
		}
	case "enter":
		sel := m.curAddr()
		if sel == "" || sel.IsRoot() {
			return m, nil // root already knows everyone
		}
		if m.introSet[sel] { // second enter on a ✓ bubble -> finalize
			m.finalizeIntroduce()
			m.introStage, m.introSet = 0, nil
		} else {
			m.introSet[sel] = true
		}
	}
	return m, nil
}

// finalizeIntroduce makes every selected bubble a mutual contact of every other.
func (m Model) finalizeIntroduce() {
	var members []addr.Address
	for a := range m.introSet {
		members = append(members, a)
	}
	for i := 0; i < len(members); i++ {
		for j := i + 1; j < len(members); j++ {
			_ = m.k.Introduce(addr.Root, members[i], members[j])
		}
	}
}

// folderChoice is one option in the folder picker. folder is passed to
// resolveFolder (""=new ./persona subdir, "."=launch dir, "name"=base/name).
type folderChoice struct {
	label  string
	folder string
}

func (m Model) clearSpawn() Model {
	m.spawnStage, m.input, m.pendingPersona, m.pendingParent, m.pendingDir = 0, "", "", "", ""
	m.folderChoices, m.folderCursor = nil, 0
	return m
}

// spawnModels is the model picker's cycle order (aliases track the latest of
// each family).
// Every entry resolves through runner.ResolveModel to a 1M-context id; "opus"
// is the fleet default (claude-opus-4-8[1m]).
var spawnModels = []string{"opus", "opus-5", "opus-5-5", "fable"}

func cycleModel(cur string, delta int) string {
	i := 0
	for j, mdl := range spawnModels {
		if mdl == cur {
			i = j
		}
	}
	n := len(spawnModels)
	return spawnModels[(i+delta+n)%n]
}

func (m Model) updateSpawning(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "esc" {
		return m.clearSpawn(), nil
	}
	if m.spawnStage == 3 {
		return m.updateSpawnOptions(msg)
	}
	if m.spawnStage == 2 {
		return m.updateFolderPick(msg)
	}
	// stage 1: type the persona
	switch msg.String() {
	case "enter":
		persona := strings.TrimSpace(m.input)
		if persona == "" {
			return m.clearSpawn(), nil
		}
		m.pendingPersona, m.input = persona, ""
		m.folderChoices, m.folderCursor = listFolders(m.baseDirFor(m.pendingParent), persona), 0
		m.spawnStage = 2
	case "backspace":
		if len(m.input) > 0 {
			m.input = m.input[:len(m.input)-1]
		}
	default:
		if len(msg.Runes) > 0 {
			m.input += string(msg.Runes)
		}
	}
	return m, nil
}

func (m Model) updateFolderPick(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "k":
		if m.folderCursor > 0 {
			m.folderCursor--
		}
	case "down", "j":
		if m.folderCursor < len(m.folderChoices)-1 {
			m.folderCursor++
		}
	case "enter":
		if len(m.folderChoices) > 0 {
			c := m.folderChoices[m.folderCursor]
			dir := resolveFolder(m.baseDirFor(m.pendingParent), c.folder, m.pendingPersona)
			_ = os.MkdirAll(dir, 0o755)
			m.pendingDir = dir
			m.spawnStage = 3 // -> options (model + grant), then spawn
			return m, nil
		}
		return m.clearSpawn(), nil
	}
	return m, nil
}

// updateSpawnOptions is spawn stage 3: pick the model (←/→) and toggle the spawn
// grant (s), then enter to create the bubble.
func (m Model) updateSpawnOptions(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "left", "h":
		m.spawnModel = cycleModel(m.spawnModel, -1)
	case "right", "l":
		m.spawnModel = cycleModel(m.spawnModel, +1)
	case "s":
		m.spawnGrant = !m.spawnGrant // grant spawn ability (depth 1)
	case "enter":
		// root authorizes; the new bubble is attached under the selected parent
		// Spawn can now fail late (the fleet couldn't be persisted, so the
		// bubble was rolled back). Say so instead of showing an empty row the
		// operator would take for a working bubble.
		if _, err := m.k.SpawnUnder(addr.Root, m.pendingParent, "", m.pendingDir,
			runner.SpawnOpts{Name: m.pendingPersona, Model: m.spawnModel, GrantSpawn: m.spawnGrant}); err != nil {
			m.Flash = "⚠ spawn failed: " + err.Error()
		}
		m.expanded[m.pendingParent] = true // reveal the new child
		m.rows = m.fleetRows()
		return m.clearSpawn(), nil
	}
	return m, nil
}

// baseDirFor returns the folder the picker is rooted at: a bubble's own folder
// (so children nest downstream of it), or the launch dir for root.
func (m Model) baseDirFor(parent addr.Address) string {
	if !parent.IsRoot() {
		if b, ok := m.k.Reg.Get(parent); ok && b.Dir != "" {
			return b.Dir
		}
	}
	return m.BaseDir
}

// listFolders builds the folder picker: "here", each immediate subdir of base
// (hidden ones skipped), then a "new ./persona" option.
func listFolders(base, persona string) []folderChoice {
	out := []folderChoice{{label: ". (here — whole project)", folder: "."}}
	if entries, err := os.ReadDir(base); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				out = append(out, folderChoice{label: e.Name() + "/", folder: e.Name()})
			}
		}
	}
	out = append(out, folderChoice{label: "+ new folder: ./" + persona, folder: ""})
	return out
}

// resolveFolder maps a (possibly blank/relative) folder to an absolute path
// downstream of base. Blank defaults to base/<persona>.
func resolveFolder(base, folder, persona string) string {
	if folder == "" {
		folder = persona
	}
	if filepath.IsAbs(folder) {
		return folder
	}
	return filepath.Join(base, folder)
}
