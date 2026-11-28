// Package kernel wires the bus, capabilities, registry, and a runner into the
// four fleet operations: Send, Contacts, Introduce, Spawn.
package kernel

import (
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
	"github.com/Sentinal-Glimpass/bubbles/internal/bus"
	"github.com/Sentinal-Glimpass/bubbles/internal/caps"
	"github.com/Sentinal-Glimpass/bubbles/internal/costmeter"
	"github.com/Sentinal-Glimpass/bubbles/internal/extlink"
	"github.com/Sentinal-Glimpass/bubbles/internal/groups"
	"github.com/Sentinal-Glimpass/bubbles/internal/health"
	"github.com/Sentinal-Glimpass/bubbles/internal/inbox"
	"github.com/Sentinal-Glimpass/bubbles/internal/notify"
	"github.com/Sentinal-Glimpass/bubbles/internal/paging"
	"github.com/Sentinal-Glimpass/bubbles/internal/registry"
	"github.com/Sentinal-Glimpass/bubbles/internal/runner"
	"github.com/Sentinal-Glimpass/bubbles/internal/sched"
	"github.com/Sentinal-Glimpass/bubbles/internal/sessions"
	"github.com/Sentinal-Glimpass/bubbles/internal/tasks"
)

// ErrNotContact is returned by Send when from may not message to.
var ErrNotContact = errors.New("kernel: recipient not in contacts")

// ErrDisabled is returned by Send when the target bubble is disabled.
var ErrDisabled = errors.New("kernel: target bubble is disabled")

// ErrNotAllowed is returned for root-only actions attempted by non-root.
var ErrNotAllowed = errors.New("kernel: action not permitted")

// Kernel is the fleet engine.
type Kernel struct {
	Bus    *bus.Bus
	Caps   *caps.Store
	Reg    *registry.Registry
	Store  *inbox.Store
	Groups *groups.Store
	Sched  *sched.Store
	Tasks  *tasks.Store

	// Notify decides, for each inbound message, whether it earns a notice and
	// whether it may wake a cold recipient. Mute is evaluated here BEFORE any
	// page-in, which is what stops noisy traffic from paying a prompt-cache
	// rewarm.
	Notify *notify.Policy

	// Cost is the per-bubble cost/efficiency tally. Without it a notification
	// win and a notification regression look identical from the outside.
	Cost *costmeter.Meter

	// Persist, when set, durably writes the fleet (the host owns the file
	// format — saveFleet lives in cmd/bubbles, not here). SpawnUnder calls it
	// SYNCHRONOUSLY before returning an address, so a returned address always
	// means "durably recorded"; if it fails, the spawn is rolled back whole and
	// the error returned. It does file I/O, so it is never called under a lock.
	// nil = no persistence layer (tests, embedded use) — spawn behaves as it
	// always did.
	Persist func() error

	// VerifierReap, when set (tests), replaces the delayed post-verdict deletion
	// of a task's verifier bubble with an inline call.
	VerifierReap func(addr.Address)

	// BrainBase is where per-bubble private brain folders live (keyed by
	// address). "" = brain seeding off.
	BrainBase string

	// DecisionsPath is the fleet's shared decisions ledger, appended through
	// LogDecision only (kernel-serialized). "" = ledger off.
	DecisionsPath string
	decisionsMu   sync.Mutex

	// RelaunchProbe is how long EnsureAlive waits to see if a *resumed* session
	// survives before falling back to a fresh one (a doomed --resume exits fast).
	// Tests set it to 0; real use gives claude a moment to fail.
	RelaunchProbe time.Duration

	// ExtSink receives every message a bubble sends to an outside agent
	// ("ext:<id>", see internal/extlink): the daemon fans it out to the agent's
	// live streams and callback. nil = no one listening (still kept in history).
	ExtSink func(m inbox.Message)
	// ExtLinks holds outside-agent links (nil = feature off). ExtRevoked is
	// called after a revoke so live streams can be closed at once.
	ExtLinks   *extlink.Store
	ExtRevoked func(id string)
	ExtPersist func() // saves the link store now (a revoke must survive a crash)

	// RelaunchBackoff is the suppression window after the FIRST failed relaunch;
	// it doubles per consecutive failure up to RelaunchBackoffCap, and after
	// relaunchGiveUpAfter consecutive failures the bubble stops being relaunched
	// at all. A failed relaunch is not free — a bubble that comes up only to die
	// has already re-paid its whole boot context — so retrying one on every
	// sweep is the single most expensive way to be wrong. 0 => the package
	// defaults; see internal/kernel/backoff.go.
	RelaunchBackoff    time.Duration
	RelaunchBackoffCap time.Duration

	// CurrentSessionID, if set, returns the LIVE session id a bubble is on now
	// (recorded by its session hook), which can differ from the launch id after an
	// in-session /resume. nil = just use the stored id.
	CurrentSessionID func(addr.Address) string

	// MemBudget is the total resident-RAM budget (bytes) for live worker
	// sessions. Sessions are packed by their ACTUAL memory — a 200 MB session
	// costs 200 MB, not a fixed slot — and when the sum exceeds the budget
	// bubbles page out until it fits, cheapest-to-rewarm first (see CacheTTL and
	// internal/paging). 0 = unlimited.
	MemBudget int64

	// WebhookBase is the advertised base URL of the daemon's incoming-webhook
	// server (e.g. "http://127.0.0.1:8899"). "" = server not running, so the
	// webhook tools report unavailable instead of handing out dead URLs.
	WebhookBase string

	// IdleTimeout pages out a session that has produced no output for this long
	// (it's genuinely idle, not mid-work). Its state survives via --resume, so it
	// wakes on next use. 0 = never page out on idleness alone (budget only).
	IdleTimeout time.Duration

	// CacheTTL is how long a bubble's prompt cache is assumed to stay alive after
	// its last activity. Evicting inside this window is not free: killing the
	// process throws the cache away, so the next use re-pays full uncached input
	// for the ENTIRE context — a free wake becomes a paid one, and for a large
	// context that one rewarm can cost more than the reclaimed RAM was worth.
	// Idle eviction therefore spares a session still inside this window; memory
	// pressure still evicts (a blown budget is not optional), but prefers the
	// bubbles that are cheapest to rewarm. 0 = protection off, i.e. exactly the
	// pre-Phase-3 behaviour.
	CacheTTL time.Duration

	// Grace is the recency floor under budget pressure: a bubble idle for less
	// than this has just been woken and has already paid one rewarm, so it is
	// ordered BEHIND every settled bubble as an eviction candidate. Without it
	// the cost ordering alone re-evicts a just-woken small-context bubble on the
	// very next sweep — a rewarm every sweep, forever, while a large idle bubble
	// never yields. It reorders WHO is evicted, never HOW MANY: if draining every
	// settled bubble still leaves the fleet over MemBudget, bubbles inside their
	// grace window are evicted too. 0 = no floor, i.e. the cost ordering alone.
	Grace time.Duration

	runner runner.Runner

	// sessions is the live session table (internal/sessions): which bubbles
	// currently have a running process. The kernel keeps the orchestration —
	// launching, killing, measuring — and delegates the table itself, so no lock
	// is ever held across a PTY write or a MemBytes probe.
	sessions *sessions.Table

	// TypingWindow is how long after a keystroke the operator counts as "actively
	// typing" in the focused bubble (messages held so they don't submit a
	// half-typed line). 0 => 10s default.
	TypingWindow time.Duration

	// OperatorAttached, when set, reports whether the operator's terminal is
	// attached right now. While it is, the bubble they're dived into is never
	// typed into — its messages wait in the inbox and are delivered when they
	// leave (UnsetFocus), so claude's screen stays exactly theirs. A detached
	// terminal leaves focus stale; that falls back to the typing-window hold so
	// the bubble's mail isn't held forever. nil = typing-window hold only.
	OperatorAttached func() bool

	focusMu     sync.Mutex
	focused     addr.Address // the bubble the operator is dived into
	heldFlushed bool         // whether the current idle backlog has already been flushed
	focusedAt   time.Time    // when the operator dived in (a dive is attended before any key is pressed)
	lastKey     atomic.Int64 // unixnano of the operator's last keystroke in the focused bubble

	notifyMu  sync.Mutex
	notified  map[addr.Address]int       // per bubble: >0 once its current backlog has been announced (nudge dedup)
	lastNudge map[addr.Address]time.Time // when we last wrote a notice to it (for stale-notice recovery)

	// now is the kernel's clock, defaulted to time.Now by New and replaced only
	// by SetClock (tests, before the kernel is shared with any goroutine). It is
	// a field rather than a method because a method cannot be stubbed, and the
	// relaunch backoff is a decision about elapsed time that tests must be able
	// to drive without sleeping.
	now func() time.Time

	// backoffMu guards relaunch, the crash-loop counter keyed by address. It is
	// its own small mutex, held only for the counter read and the counter write
	// and NEVER across a launch, a Kill or a probe sleep — the same discipline as
	// HealthManager.pumpMu. See internal/kernel/backoff.go for why the state
	// cannot live in internal/sessions and how the read/launch/write sequence is
	// made safe against concurrent callers.
	backoffMu sync.Mutex
	relaunch  map[addr.Address]*relaunchState

	// compactMu guards pendingCompacts, the deferred `/compact` queue keyed by
	// address. Its own small mutex, held only for the map read and the map write
	// and NEVER across a PTY write — the same discipline as backoffMu. See
	// internal/kernel/compact.go for why compaction has to be deferred at all.
	compactMu       sync.Mutex
	pendingCompacts map[addr.Address]pendingCompact
}

func (k *Kernel) clearNudge(a addr.Address) {
	k.notifyMu.Lock()
	k.notified[a] = 0
	// The recovery clock is cleared too: the bubble has just drained its
	// inbox, so the next arrival is a fresh backlog that deserves a prompt
	// announcement rather than waiting out the previous notice's staleness.
	delete(k.lastNudge, a)
	k.notifyMu.Unlock()
}

// SetFocus marks the bubble the operator is dived into. Entry starts IDLE (not
// typing) — diving in is not typing — so a message delivers/flush promptly while
// you're just viewing; only real keystrokes (NoteKeystroke) mark active typing.
func (k *Kernel) SetFocus(a addr.Address) {
	k.lastKey.Store(0) // reset any carried-over typing state from another bubble
	k.focusMu.Lock()
	k.focused, k.heldFlushed, k.focusedAt = a, false, time.Now()
	k.focusMu.Unlock()
}

// NoteKeystroke records an operator keystroke in the focused bubble (called per
// key by the dive-in loop) so we can tell active typing from idle viewing.
func (k *Kernel) NoteKeystroke() { k.lastKey.Store(time.Now().UnixNano()) }

// typingActive reports whether the operator has typed within TypingWindow.
//
// This is the SHORT window (10s by default, configurable) and it answers a
// mechanical question: would typing a line in right now submit the operator's
// half-written prompt? It must stay short, because everything it gates is held
// mail waiting to be delivered the moment the operator pauses. Do not conflate
// it with operatorPresent, which answers a much slower question over the same
// keystroke clock — see the comment there.
func (k *Kernel) typingActive() bool {
	w := k.TypingWindow
	if w <= 0 {
		w = 10 * time.Second
	}
	last := k.lastKey.Load()
	return last != 0 && time.Since(time.Unix(0, last)) < w
}

// UnsetFocus clears focus and, if the just-left bubble has unread mail, nudges it
// once so the agent picks the backlog up.
func (k *Kernel) UnsetFocus(a addr.Address) {
	k.focusMu.Lock()
	if k.focused == a {
		k.focused = ""
	}
	k.focusMu.Unlock()
	k.flushHeldBacklog(a)
}

// FlushHeldIfIdle delivers the focused bubble's backlog once the operator stops
// typing — so a message that arrived mid-keystroke shows up as soon as you pause,
// not only when you leave. Called on a short ticker. It nudges at most once per
// typing pause (heldFlushed), and does nothing while typing is active.
func (k *Kernel) FlushHeldIfIdle() {
	if k.typingActive() || k.attendedDive() { // attended dive: held until they leave
		k.focusMu.Lock()
		k.heldFlushed = false // typing resumed; a later pause may flush again
		k.focusMu.Unlock()
		return
	}
	k.focusMu.Lock()
	foc := k.focused
	if foc == "" || k.heldFlushed {
		k.focusMu.Unlock()
		return
	}
	k.heldFlushed = true
	k.focusMu.Unlock()
	k.flushHeldBacklog(foc)
}

// presenceWindow is how long after a keystroke a dive still counts as attended.
// It is deliberately NOT TypingWindow and deliberately not configurable.
//
// The two windows answer different questions over the same keystroke clock, and
// collapsing them breaks whichever one is sacrificed:
//
//   - typingActive (10s, configurable): "would a write land in a half-typed
//     line?" Short by necessity — held mail is waiting on it, so a long window
//     means mail sits idle while the operator merely reads.
//   - presenceWindow (2m, fixed): "is this focus a live human, or a focus left
//     behind by a terminal that detached mid-dive?" Generous by necessity — an
//     operator reading output for a minute is still present, and interrupting
//     them is the cost of getting this wrong in one direction. Getting it wrong
//     in the other direction cost far more (3cfb0d9): focus is never unset on a
//     detached client, so a bubble could sit exempt from recovery for hours.
//
// It is fixed rather than derived from TypingWindow because TypingWindow is
// tuned for input safety; scaling presence with it would let an operator who
// shortened their typing window silently disable recovery-skip, or one who
// lengthened it re-create the stale-focus stall.
const presenceWindow = 2 * time.Minute

// operatorPresent reports whether the operator has typed anything recently —
// the signal that a dive/focus is live rather than a stale focus left behind by
// a detached terminal.
//
// Both halves of the condition are load-bearing. last == 0 is a focus that has
// never seen a keystroke (SetFocus zeroes it), and the elapsed-window branch is
// the one 3cfb0d9 exists for: an operator who DID type and then walked away.
// That is the production case — a live-looking focus that nothing will ever
// clear — and it is the reason this cannot be a plain non-zero test.
func (k *Kernel) operatorPresent() bool {
	last := k.lastKey.Load()
	return last != 0 && time.Since(time.Unix(0, last)) < presenceWindow
}

// DiveAttended reports whether a human is, right now, looking at bubble a.
//
// It exists because the two existing signals both answer it wrongly:
//
//   - isFocused alone says yes forever. Focus is cleared by a deferred
//     UnsetFocus, so a terminal that dropped mid-dive leaves it set — the stale
//     focus 3cfb0d9 was written about. Gating a background pump on it would
//     exempt a bubble from compaction for as long as the daemon lives.
//   - isFocused && typingActive says no far too readily. TypingWindow is 10
//     seconds and SetFocus deliberately ZEROES the keystroke clock, so an
//     operator who dives in to read — and never types — is never protected at
//     all. That is the ordinary case, and it is why background writes were
//     landing on the screen mid-conversation.
//
// So: attended means focused, and either the dive itself or a keystroke is
// recent. presenceWindow (2m) is the right clock — the same one that decides
// whether a focus is a live human or a leftover — and it self-heals, since a
// stale focus simply ages out of it.
//
// This gates BACKGROUND writes only. Interactive paths (the operator's own
// command, a bubble's compact() tool call) must never consult it: making a
// deliberate human request a silent no-op is the opposite of the fix.
func (k *Kernel) DiveAttended(a addr.Address) bool {
	k.focusMu.Lock()
	focused, at := k.focused, k.focusedAt
	k.focusMu.Unlock()
	if a == "" || a != focused {
		return false
	}
	if !at.IsZero() && time.Since(at) < presenceWindow {
		return true // just dived in; no keystroke needed to count as present
	}
	return k.operatorPresent()
}

// holdForOperator reports whether writes into a must wait for the operator:
// a is the bubble they're dived into, and either their terminal is attached
// (hold until they leave) or they're mid-keystroke (don't submit a half-typed
// line).
func (k *Kernel) holdForOperator(a addr.Address) bool {
	return k.isFocused(a) && (k.attendedDive() || k.typingActive())
}

// attendedDive reports whether the operator's terminal is attached, so a dive
// is being watched rather than left behind by a detached client.
func (k *Kernel) attendedDive() bool {
	return k.OperatorAttached != nil && k.OperatorAttached()
}

// isFocused reports whether a is the currently dived-into bubble.
func (k *Kernel) isFocused(a addr.Address) bool {
	k.focusMu.Lock()
	defer k.focusMu.Unlock()
	return a != "" && a == k.focused
}

// New builds a Kernel over the given runner, with root seeded.
func New(r runner.Runner) *Kernel {
	k := &Kernel{
		Bus:           bus.New(),
		Caps:          caps.New(),
		Reg:           registry.New(),
		Store:         inbox.New(),
		Groups:        groups.New(),
		Sched:         sched.New(),
		Tasks:         tasks.New(),
		RelaunchProbe: 800 * time.Millisecond,
		runner:        r,
		sessions:      sessions.New(),
		notified:      map[addr.Address]int{},
		lastNudge:     map[addr.Address]time.Time{},
		Cost:          costmeter.New(),
		now:           time.Now,

		RelaunchBackoff:    defaultRelaunchBackoff,
		RelaunchBackoffCap: defaultRelaunchBackoffCap,
		relaunch:           map[addr.Address]*relaunchState{},
		pendingCompacts:    map[addr.Address]pendingCompact{},
	}
	// The ceiling is constructed with the package defaults and has no bypass:
	// it is the last line of defense against the 632fe95 flood, so nothing
	// above it (rule, capability, config) can raise or disable it.
	k.Notify = notify.NewPolicy(k.muteRules, notify.NewCeiling(notify.DefaultCeilingPerMinute, notify.DefaultCeilingBurst))
	return k
}

// IsHot reports whether a has a live (resident) session.
func (k *Kernel) IsHot(a addr.Address) bool { return k.sessions.IsHot(a) }

// EnforceBudget pages out worker sessions — the ones cheapest to rewarm, which
// under CacheTTL == 0 is plain coldest-first LRU — until the sum
// of live sessions' ACTUAL resident memory fits within MemBudget (root is always
// resident and never counts). Paging out = kill the process; the registry entry,
// inbox, and session id persist, so the bubble resumes on next use. Called after
// each launch and periodically by the app, so a session that grows over time is
// caught. Measuring is done outside the lock.
func (k *Kernel) EnforceBudget() {
	if k.MemBudget <= 0 {
		return
	}
	// Gather under the lock, measure outside it, decide, then mutate and kill —
	// see internal/kernel/paging.go for why each of those lives where it does.
	// WHICH bubbles go is the pure policy's call (cheapest to rewarm first, not
	// blindly coldest); how many go is still whatever the budget demands.
	k.pageOut(paging.Victims(k.pagingConfig(), k.candidates(k.gatherLive(), true)))
}

// RelaunchSession bounces a HOT bubble's session so config that is baked in at
// launch picks up a change made while it was running — specifically the model
// (--model) and whether the spawn/edit/delete/introduce/broadcast tools are
// offered (BUBBLE_SPAWNABLE is written from CanSpawn when the mcp-config is
// generated, so a live session keeps its old tool list until relaunched). The
// conversation resumes via --resume; an in-progress turn is lost. No-op for root
// or a cold bubble — its next launch already uses current config.
func (k *Kernel) RelaunchSession(a addr.Address) {
	if a.IsRoot() || !k.IsHot(a) {
		return
	}
	k.sessions.Delete(a)
	_ = k.runner.Kill(a)
	// NOT metered as a rewarm. The cache really is discarded here, but this
	// bounce is triggered by an operator editing a model/capability — its rate
	// is a function of config churn, not of the paging policy. Counting it would
	// give FRewarms a floor of noise independent of eviction, and FRewarms is the
	// number Phase 3 will be judged by. Crash-restarts (KeepAlive) and cold mail
	// wakes (RecoverUnread) go through EnsureAlive and DO count: those are
	// genuinely rewarms the fleet paid for because the bubble was not resident.
	k.ensureAlive(a, false) // relaunch with current config (resumes the conversation)
}

// SetEnabled parks or un-parks a bubble. Disabling hides it from every bubble's
// contacts, stops it immediately (kills its session), and blocks any relaunch —
// so it can't be woken by a dive, message, schedule, or webhook until re-enabled.
// Root can't be disabled. Its inbox and conversation are preserved; on re-enable
// it wakes and resumes normally.
func (k *Kernel) SetEnabled(a addr.Address, enabled bool) {
	if a.IsRoot() {
		return
	}
	k.Reg.SetDisabled(a, !enabled)
	if enabled {
		// Re-enabling is the operator saying "I fixed it": a bubble the fleet had
		// given up relaunching gets a clean slate, so park/un-park is the reset
		// gesture for a crash loop as well as for a disabled bubble.
		k.ClearRelaunchFailures(a)
	}
	if !enabled { // stop it now
		s := k.sessions.Take(a)
		if s != nil {
			_ = s.Close()
		}
		_ = k.runner.Kill(a)
	}
}

// EvictIdle pages out live worker sessions that have produced no output for
// longer than IdleTimeout — genuinely idle sessions (sitting at a prompt), as
// opposed to ones actively working (which stream output). Their conversation
// survives via --resume, so they wake on next use. Root is never touched. This
// keeps the resident set to sessions that are actually doing something, instead
// of holding every session hot until the memory budget forces eviction.
// isAlwaysOn reports whether a is an always-on receiver.
func (k *Kernel) isAlwaysOn(a addr.Address) bool {
	if b, ok := k.Reg.Get(a); ok {
		return b.AlwaysOn
	}
	return false
}

// KeepAlive launches any always-on receiver that isn't currently running, so a
// critical receiver always has a live session ready for instant delivery.
// Called at boot and on a periodic sweep.
func (k *Kernel) KeepAlive() {
	for _, a := range k.Reg.AlwaysOnAddrs() {
		if s := k.session(a); s == nil || !s.Alive() {
			k.EnsureAlive(a)
		}
	}
}

func (k *Kernel) EvictIdle() {
	if k.IdleTimeout <= 0 {
		return
	}
	// The policy applies both bars: past IdleTimeout AND past CacheTTL, so a
	// session whose prompt cache is still alive is spared (nothing is asking for
	// its RAM, so killing it would buy nothing and cost a full uncached rewarm).
	// Always-on receivers stay hot for instant delivery; root is never touched.
	// measureMem is false: IdleVictims sorts on IdleFor alone and never reads
	// MemBytes, so probing every live session's cgroup on the 60s sweep would buy
	// nothing.
	cand := k.candidates(k.gatherLive(), false)
	k.pageOut(paging.IdleVictims(k.pagingConfig(), k.IdleTimeout, cand))
}

// Usage is a per-session resource snapshot for the dashboard.
type Usage struct {
	Addr addr.Address
	Name string
	Mem  uint64        // resident bytes
	CPU  time.Duration // cumulative CPU consumed
}

// SampleUsage returns a resource snapshot of every live worker session (root
// excluded). CPU is cumulative; the caller diffs successive samples over wall
// time to get a percentage. Measuring is done outside the session lock.
func (k *Kernel) SampleUsage() []Usage {
	live := k.sessions.Live()
	out := make([]Usage, 0, len(live))
	for _, e := range live {
		name := e.Addr.String()
		if b, ok := k.Reg.Get(e.Addr); ok {
			name = b.Label()
		}
		out = append(out, Usage{Addr: e.Addr, Name: name, Mem: e.Session.MemBytes(), CPU: e.Session.CPUTime()})
	}
	return out
}

// StuckSamples snapshots every ALREADY-HOT worker session for the stuck-bubble
// detector (internal/health). It is strictly an observation: it walks the live
// session table, so a cold bubble is simply absent — nothing here launches,
// resumes or writes to anything, and it must stay that way. Waking a bubble to
// ask whether it is wedged would cost the prompt-cache rewarm the detector
// exists to avoid.
//
// LastActivity/RecentOutput are read outside the session-table lock, exactly as
// SampleUsage does, because they take the session's own mutex.
func (k *Kernel) StuckSamples() []health.Sample {
	live := k.sessions.Live()
	out := make([]health.Sample, 0, len(live))
	for _, e := range live {
		// UnreadCount, not NotifiableCount. "Muted" means "never spend a notice
		// on this" and is set both by a mute rule AND by inline delivery — and
		// an inlined message is precisely work that was handed straight to the
		// bubble. Counting only notifiable mail would therefore blind the
		// detector to the commonest wedge: a bubble handed a body it never acted
		// on. Read state is set only by Take, i.e. by the bubble's own inbox()
		// call, so UnreadCount is exactly "work handed over and not consumed".
		mail := 0
		if k.Store != nil {
			mail = k.Store.UnreadCount(e.Addr)
		}
		out = append(out, health.Sample{
			Addr:         e.Addr,
			LastActivity: e.Session.LastActivity(),
			RecentOutput: e.Session.RecentOutput(),
			UnreadMail:   mail,
			Alive:        e.Session.Alive(),
		})
	}
	return out
}

// clockNow returns the kernel's clock. It reads the injectable now field (set
// to time.Now by New) rather than calling time.Now directly, so a test can hold
// time still — the crash-loop backoff is a time-based decision and asserting on
// it must not mean sleeping. A zero-value Kernel (not built by New) still gets
// the wall clock rather than panicking.
func (k *Kernel) clockNow() time.Time {
	if k.now == nil {
		return time.Now()
	}
	return k.now()
}

// SetClock replaces the kernel's clock (tests only). Passing nil restores the
// wall clock.
func (k *Kernel) SetClock(now func() time.Time) { k.now = now }

func (k *Kernel) setSession(a addr.Address, s runner.Session) { k.sessions.Set(a, s) }

func (k *Kernel) session(a addr.Address) runner.Session { return k.sessions.Get(a) }

// Send files a message in the recipient's inbox. The recipient is then notified
// without interruption: a short "you have mail" line is queued into its session
// (picked up on its next turn), prompting it to call inbox(). Messages to root
// blink the dashboard instead.
func (k *Kernel) Send(from, to addr.Address, subject, body string, replyTo int, urgent bool) (int, error) {
	if !k.Caps.CanSend(from, to) {
		return 0, ErrNotContact
	}
	if extlink.IsExt(to) {
		return k.sendToExt(from, to, subject, body, replyTo), nil
	}
	if !from.IsRoot() && !to.IsRoot() {
		if b, ok := k.Reg.Get(to); ok && b.Disabled {
			return 0, ErrDisabled
		}
	}
	// Enforced route, cheap half: a worker with an open task cannot pass an
	// unverified "done" off to its assigner — the subject is annotated so only
	// the kernel's own "✅ task verified" notice reads as completion. (One map
	// scan; send stays fast and is never blocked.)
	if tid := k.Tasks.OpenBetween(from, to); tid != "" {
		subject = "[task " + tid + " open — unverified] " + subject
	}
	return k.fileAndNotify(from, to, subject, body, replyTo, urgent), nil
}

// fileAndNotify does the actual delivery (files the message, wires the reply
// grant, and nudges the recipient) WITHOUT a permission check — callers that are
// already authorized (Send after CanSend, BroadcastBy over its own subtree) use
// it directly.
func (k *Kernel) fileAndNotify(from, to addr.Address, subject, body string, replyTo int, urgent bool) int {
	fromName := ""
	if b, ok := k.Reg.Get(from); ok {
		fromName = b.Label()
	}
	return k.deliverMessage(from, fromName, to, subject, body, replyTo, urgent, true)
}

// deliverMessage is the shared delivery core. replyGrant is false for
// programmatic senders (webhooks) that have no address a bubble could reply to.
func (k *Kernel) deliverMessage(from addr.Address, fromName string, to addr.Address, subject, body string, replyTo int, urgent, replyGrant bool) int {
	// An always-on receiver treats EVERY message as urgent: deliver to its (kept-
	// hot) session immediately, never leave it pooled for the slow drain. This is
	// what removes the route-urgency dependency for critical receivers.
	if k.isAlwaysOn(to) {
		urgent = true
	}
	id := k.Store.Append(inbox.Message{From: from, FromName: fromName, To: to, Subject: subject, Body: body, ReplyTo: replyTo})
	if replyGrant {
		k.Caps.AddContact(to, from) // reply grant: the recipient can always reply to whoever messaged it
	}
	if to == addr.Root {
		_ = k.Bus.Send(bus.Message{From: from, To: to, Subject: subject, Body: body}) // blink the dashboard (root is the human; always notified)
	}
	// Pre-flight, BEFORE any policy state is spent. Both arms below end in "no
	// write happens", and Decide MUTATES: it spends an INV-1 token and, on the
	// non-urgent path, opens a coalescing window that policy.go grants only to
	// a message that is actually written. Deciding first and bailing after
	// would let followers buffer against a window this kernel never honoured,
	// and would discard a rendered Inline body with no counter behind it.
	//
	// While the operator is ACTIVELY TYPING in the recipient, hold the
	// notification: typing it in would submit their half-written line. It
	// stays in the inbox and is delivered as soon as they pause
	// (FlushHeldIfIdle) or leave (UnsetFocus). If they're just idle-viewing
	// the bubble, deliver normally so they see it.
	if k.holdForOperator(to) {
		// Held, not dropped: FlushHeldIfIdle/UnsetFocus deliver it. It is still
		// a notice this kernel chose not to write, and every suppression must
		// be observable or it is indistinguishable from a message we lost.
		k.Cost.Add(to, costmeter.FNoticesSuppressed, 1)
		return id
	}
	hot := k.IsHot(to)
	if !urgent && !hot {
		// A previously-run but paged-out bubble (it has a SessionID) stays
		// pooled for the periodic DrainInboxes, so we don't wake a whole
		// sleeping fleet on every message. Only a never-launched bubble boots
		// here: a freshly-spawned worker awaiting its first task must start
		// when a charter is delegated to it -- the "spawn a worker and message
		// it a charter" flow.
		if sid, ok := k.Reg.SessionID(to); !ok || to.IsRoot() || sid != "" {
			// Pooled for the periodic DrainInboxes rather than notified now --
			// again a suppression, and again it must be counted.
			k.Cost.Add(to, costmeter.FNoticesSuppressed, 1)
			return id
		}
	}

	// Notification policy runs HERE, before anything that could page the
	// recipient in. A muted message must not wake a cold bubble: the wake is a
	// full prompt-cache rewarm and is the dominant cost of noisy traffic, so
	// suppressing only the notice would leave that cost untouched. The message
	// is already filed above, so a Suppress loses nothing.
	//
	// The match key a mute rule is written against is the STABLE identifier:
	// the webhook source for programmatic mail, the sender's address
	// otherwise. The decorated persona label is display only -- matching on it
	// would break every rule the day a sender is renamed.
	source := from.String()
	if from == WebhookFrom && fromName != "" {
		source = fromName
	}
	display := from.String()
	if fromName != "" {
		display += " (" + fromName + ")"
	}
	d, prevAnnounced, notifiable := k.decide(to, id, source, display, subject, body, urgent, hot)
	if !notifiable {
		return id
	}

	wrote := false
	switch {
	case urgent:
		// NOTE: d.Wake is near-vacuous on this arm -- for an urgent message it
		// is true exactly when the bubble is cold, so `hot || d.Wake` is
		// almost always true. That is fine and it is NOT the safety gate. The
		// real wake veto is the `!notifiable` early return above: a muted
		// message returns there and never reaches EnsureAlive, which is the
		// entire cost saving of this phase. Do not "simplify" this condition
		// away on the grounds that it looks redundant -- keep the Suppress
		// return, and keep d.Wake here so a future non-urgent wake policy
		// (AlwaysOn, or a Rollup that must never wake) is honoured.
		if hot || d.Wake {
			wrote = k.writeNotice(to, k.EnsureAlive(to), d)
		}
	case hot:
		wrote = k.writeNotice(to, k.session(to), d)
	default:
		// First launch: pre-flight above already established this is a
		// never-launched, non-root bubble.
		wrote = k.writeNotice(to, k.EnsureAlive(to), d)
	}
	if !wrote {
		// Unreachable after all (disabled bubble, failed launch): give back
		// the announcement claim so the backlog is not recorded as advertised
		// when no notice exists.
		k.unclaimAnnounced(to, d.Announce, prevAnnounced)
	}
	return id
}

// deliverWhenReadyThen waits until a's session has produced output — its TUI is
// up and accepting input — before typing the line in, so a message that boots a
// cold bubble isn't typed into a still-initializing claude (where it would sit
// unsubmitted until something else pressed Enter). Bounded by a timeout, after
// which it delivers anyway. Runs off the send path (in a goroutine).
//
// onWritten (may be nil) runs ONLY after the line has actually been written.
// Anything that treats the message as consumed belongs there and nowhere else:
// this function can return without writing at all (the session died while
// booting, or never became ready before the deadline), and a message marked
// consumed by a write that never happened is content nobody will ever see.
func (k *Kernel) deliverWhenReadyThen(a addr.Address, line []byte, onWritten func()) {
	write := func(s runner.Session) {
		if _, err := s.Write(line); err == nil && onWritten != nil {
			onWritten()
		}
	}
	deadline := time.Now().Add(35 * time.Second) // covers a long resume + the summary-menu autopilot
	for time.Now().Before(deadline) {
		s := k.session(a)
		if s == nil || !s.Alive() {
			return // never written: the caller's consume hook must not run
		}
		if s.InputReady() {
			write(s)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	if s := k.session(a); s != nil && s.Alive() {
		write(s)
	}
}

// DrainInboxes is the periodic full sweep: it wakes cold bubbles that have unread
// mail and (re)nudges them, so no message goes unseen — including after a restart,
// where every bubble with pending mail gets re-notified.
func (k *Kernel) DrainInboxes() { k.RecoverUnread(false) }

// RecoverUnread nudges bubbles that have unread mail they haven't been told about
// (or whose earlier notice went stale). It's the safety net behind the fast send
// path: a lost/never-landed notice is recovered here, so an inbox can't grow
// silently. hotOnly=true does the cheap frequent pass (only bubbles already
// running — just a PTY write); hotOnly=false is the full drain, paging cold
// bubbles in with bounded concurrency. The focused bubble is skipped so the
// operator's typing isn't interrupted.
func (k *Kernel) RecoverUnread(hotOnly bool) {
	type job struct {
		a    addr.Address
		d    notify.Decision
		prev int
	}
	var jobs []job
	operatorAway := !k.operatorPresent()
	for _, b := range k.Reg.All() {
		if b.Addr.IsRoot() {
			continue
		}
		// Skip the focused bubble only while the operator is actually AROUND
		// (recent keystrokes). Focus is not unset when a terminal client
		// detaches mid-dive, so skipping unconditionally exempted exactly the
		// bubble the operator lives in from recovery — unread mail sat there for
		// hours until a manual reopen (3cfb0d9).
		if k.isFocused(b.Addr) && (!operatorAway || k.attendedDive()) {
			continue
		}
		hot := k.IsHot(b.Addr)
		if hotOnly && !hot {
			continue
		}
		// One decision point with the send path: the notifiable count is read,
		// the policy consulted and the announcement claimed in a single critical
		// section shared with deliverMessage, so a send racing this sweep cannot
		// produce a second notice for the same backlog.
		if d, prev, ok := k.decideRecovery(b.Addr); ok {
			jobs = append(jobs, job{b.Addr, d, prev})
		}
	}
	if len(jobs) == 0 {
		return
	}
	const workers = 4
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			var s runner.Session
			if hotOnly {
				s = k.session(j.a)
			} else {
				s = k.EnsureAlive(j.a) // page a cold bubble in so it has a terminal to notify
			}
			// writeNotice handles the still-booting case (deferred write) and
			// meters what it costs; no PTY write happens under notifyMu.
			if !k.writeNotice(j.a, s, j.d) {
				// Unreachable after all (disabled bubble, failed launch): give
				// back the claim so the backlog is not recorded as advertised
				// when no notice exists, and the next sweep retries it.
				k.unclaimAnnounced(j.a, j.d.Announce, j.prev)
			}
		}(j)
	}
	wg.Wait()
}

// EnsureAlive returns a live session for a, relaunching it if its process has
// died. It first tries to resume the bubble's prior conversation; if that
// session id no longer exists (the resumed process exits at once), it starts a
// fresh session seeded with the persona. Root is never auto-launched here (it is
// managed via StartRoot / dive-in). Returns nil if a has no launchable session.
func (k *Kernel) EnsureAlive(a addr.Address) runner.Session { return k.ensureAlive(a, true) }

// EnsureForOperator is EnsureAlive for the operator opening a bubble. Entering a
// bubble means "give me a claude session here": a crash-loop backoff or give-up
// is a guard against background sweeps re-paying a doomed launch, not against
// the operator, so it is cleared first. ensureAlive itself already resumes the
// stored conversation and falls back to a FRESH session when that conversation
// is gone, so the operator always lands in a live session unless the launch
// itself genuinely cannot start.
func (k *Kernel) EnsureForOperator(a addr.Address) runner.Session {
	if cur := k.session(a); cur == nil || !cur.Alive() {
		k.ClearRelaunchFailures(a)
	}
	return k.ensureAlive(a, true)
}

// ensureAlive is EnsureAlive with control over the rewarm metric. meterRewarm
// is false for the ONE caller whose relaunch is not paging-induced
// (RelaunchSession, a deliberate config bounce): see the note there.
func (k *Kernel) ensureAlive(a addr.Address, meterRewarm bool) runner.Session {
	cur := k.session(a)
	if a.IsRoot() {
		return cur
	}
	if cur != nil && cur.Alive() {
		return cur
	}
	b, ok := k.Reg.Get(a)
	if !ok {
		return cur // unregistered address: nothing to relaunch
	}
	if b.Disabled {
		return nil // parked: refuse to launch until re-enabled
	}
	// Crash-loop gate. A bubble that has just failed to launch is left cold
	// until its backoff window elapses, and one that has failed
	// relaunchGiveUpAfter times in a row is not relaunched at all. This is read
	// BEFORE the launch and the outcome written after it, under epoch, with the
	// lock released across everything slow: see internal/kernel/backoff.go. A
	// healthy bubble never has state here, so its path is a map lookup and is
	// otherwise unchanged.
	//
	// The dead session is released BEFORE the gate, not after it. Reaching here
	// means cur is not alive, so its PTY and fds are pure waste whether or not a
	// relaunch follows; returning early without closing would leak them on every
	// suppressed retry and leak them permanently on a give-up, since no later
	// attempt gets past the gate. Closing unconditionally is also what the code
	// did before the gate existed.
	if cur != nil {
		_ = cur.Close()
	}
	epoch, mayLaunch := k.relaunchAllowed(a)
	if !mayLaunch {
		// FRewarms is NOT touched: a relaunch that never happened rewarmed
		// nothing. What is metered is the suppression itself — every suppression
		// path in this repo increments a counter, so a refusal to act is as
		// visible in the telemetry as an action.
		if k.Cost != nil {
			k.Cost.Add(a, costmeter.FRelaunchesSuppressed, 1)
		}
		return nil
	}
	// The session id is read into a LOCAL here and every use below is that local.
	// It lives in the registry map, which SyncSessionIDs and other ensureAlive
	// callers write concurrently; re-reading it at each site could hand the
	// resume branch one id and the launch call another, resuming the wrong
	// conversation or none. One read, one coherent decision.
	sid, _ := k.Reg.SessionID(a)
	// If the session switched conversations (/resume) while it was running, resume
	// the one it's actually on now, not the id we launched with.
	if k.CurrentSessionID != nil {
		if cur := k.CurrentSessionID(a); cur != "" {
			sid = cur
			// Launch path: this bubble has genuinely moved conversation, so the
			// fleet must be marked dirty and re-saved. RecordSessionID (not
			// SetSessionIDForSave) is what does that — see registry for the split.
			k.Reg.RecordSessionID(a, cur)
		}
	}
	// A stored SessionID means this bubble has run before, and we are here
	// because it is no longer live — i.e. it was paged out (budget, idleness, a
	// relaunch, or a crash). Relaunching it re-pays full uncached input for the
	// whole conversation, and that is what a REWARM is. A bubble with no stored
	// id is a first-ever launch: it had no prompt cache to lose, so counting it
	// would inflate the very metric this phase is judged by. Derived from the
	// existing id rather than a new "was paged out" field, so no second source
	// of truth can drift from the session table.
	wasPagedOut := meterRewarm && sid != ""
	// Try to resume the existing conversation.
	if sid != "" {
		if sess, err := k.runner.Launch(a, b.Dir, runner.SpawnOpts{Persona: b.Label(), Model: b.Model, SessionID: sid, Resume: true}); err == nil {
			// A resume can fail two ways: the process exits (Alive false), or claude
			// has no record of the id and prints "No conversation found" (e.g. the
			// session was never persisted because the bubble stalled, or its working
			// dir changed). Either way, fall through to a fresh session — which keeps
			// the bubble's pending inbox messages (those live in our store).
			if k.resumeHealthy(sess) {
				k.noteRelaunchSuccess(a) // healthy again: counter, window and give-up all cleared
				k.noteRewarm(a, wasPagedOut)
				k.setSession(a, sess)
				k.EnforceBudget() // page in -> may page out a colder bubble
				return sess
			}
			_ = sess.Close()
		}
	}
	// Fresh session with a new id, seeded with the persona and its charter/goal.
	// Recorded through the launch-path setter so the new id marks the fleet dirty
	// and actually reaches fleet.json; a plain SetSessionIDForSave here is how ids used
	// to be lost, leaving the next launch to resume a conversation that had been
	// superseded.
	sid = newSessionID()
	k.Reg.RecordSessionID(a, sid)
	sess, err := k.runner.Launch(a, b.Dir, runner.SpawnOpts{Persona: b.Label(), Goal: b.Goal, Model: b.Model, SessionID: sid, Resume: false})
	if err != nil {
		// A failed launch is metered as nothing (no FRewarms: nothing was warmed)
		// but it IS counted as a crash-loop failure, which is what stops the next
		// sweep from paying for the same attempt again.
		k.noteRelaunchFailed(a, epoch)
		return nil
	}
	if k.RelaunchProbe > 0 {
		time.Sleep(k.RelaunchProbe) // a launch that dies at once (bad dir/args) shouldn't be handed back as a live PTY
		if !sess.Alive() {
			_ = sess.Close()
			k.noteRelaunchFailed(a, epoch) // came up and died at once: the expensive kind of failure
			return nil
		}
	}
	k.noteRelaunchSuccess(a)
	// NOT a rewarm. Reaching here means the resume did not happen: claude has no
	// record of the session id, so this is a FRESH conversation with no context
	// to re-pay. Nothing was rewarmed — the cache we would have been charged for
	// re-establishing does not exist on the other side. Counting it would put a
	// floor of noise under FRewarms that no paging policy can move, and FRewarms
	// is the number this phase is judged by.
	k.setSession(a, sess)
	k.EnforceBudget()
	return sess
}

// Status reports the delivery state of messages from sent: delivered / read /
// replied, each labeled with the recipient's address and role.
func (k *Kernel) Status(from addr.Address) []string {
	var out []string
	for _, m := range k.Store.Sent(from) {
		state := "delivered"
		if m.Read {
			state = "read, no reply"
		}
		if m.Replied {
			state = "replied"
		}
		to := m.To.String()
		if b, ok := k.Reg.Get(m.To); ok && b.Label() != "" {
			to += " (" + b.Label() + ")"
		}
		out = append(out, fmt.Sprintf("[%d] to %s — %q: %s", m.ID, to, m.Subject, state))
	}
	return out
}

// Inbox returns owner's unread messages (marking them read), each labeled with
// the sender's address and role.
func (k *Kernel) Inbox(owner addr.Address) []string {
	k.clearNudge(owner)   // read -> a future message re-announces
	k.Notify.Clear(owner) // and drop any pending coalescing batch: it summarises mail this call is about to hand over
	var out []string
	for _, m := range k.Store.Take(owner) {
		from := m.From.String()
		if m.FromName != "" {
			from += " (" + m.FromName + ")"
		}
		out = append(out, fmt.Sprintf("[%d] from %s — %s: %s", m.ID, from, m.Subject, m.Body))
	}
	return out
}

// Contacts returns who owner may message, filtered to bubbles that still exist
// (root always qualifies). This is belt-and-suspenders against a stale capability
// edge ever surfacing a deleted bubble as a ghost contact.
func (k *Kernel) Contacts(owner addr.Address) []addr.Address {
	var out []addr.Address
	for _, c := range k.Caps.Contacts(owner) {
		if c.IsRoot() {
			out = append(out, c)
			continue
		}
		if b, ok := k.Reg.Get(c); ok && !b.Disabled { // hide disabled bubbles from contact lists
			out = append(out, c)
		}
	}
	return out
}

// Forget drops one of owner's contacts so it can no longer send to it (root is
// never removable). Used by the forget() tool for contact-list hygiene.
func (k *Kernel) Forget(owner, contact addr.Address) error {
	if contact.IsRoot() {
		return ErrNotAllowed
	}
	k.Caps.RemoveContact(owner, contact)
	return nil
}

// SyncSessionIDs refreshes each bubble's stored SessionID from its live session
// hook, so a conversation switched via /resume in a still-running session is
// captured before the fleet is persisted. No-op without CurrentSessionID.
//
// It writes through SetSessionIDForSave, the NON-dirtying setter, and must keep doing
// so: this runs inside OnPersist immediately before saveFleet, freshening
// values that are about to be written anyway. Marking the fleet dirty from here
// would land after the persist loop captured its version and make every save
// schedule the next one, forever. The launch path uses RecordSessionID instead,
// which is where a genuinely new id gets its dirty mark.
func (k *Kernel) SyncSessionIDs() {
	if k.CurrentSessionID == nil {
		return
	}
	for _, b := range k.Reg.All() {
		if cur := k.CurrentSessionID(b.Addr); cur != "" {
			k.Reg.SetSessionIDForSave(b.Addr, cur)
		}
	}
}

// Compact asks a running bubble to compact its OWN conversation — QUEUEING the
// `/compact` slash command (with an optional focus) to be typed into its session
// once its current turn ends. A bubble calls this at a natural checkpoint (task
// done, key context written down) so its context is reclaimed deliberately
// instead of auto-compacting only once it's near the limit. It errors if the
// bubble is cold: there is nothing to compact and nothing worth waking.
//
// It DOES NOT WRITE. It used to, and that was the bug: the caller is a bubble
// invoking the compact() tool from inside its own turn, so it is mid-turn by
// construction, not accepting input, and the keystrokes were swallowed while the
// tool reply promised a compaction that never happened. FlushPendingCompacts
// does the write, once the turn has actually ended; see compact.go.
//
// AUTOMATED callers (anything on a ticker) still use SystemCompact, which is a
// separate, unchanged mechanism: it is called from a sweep at a moment the
// bubble is already idle, so its inline write is correct there.
func (k *Kernel) Compact(a addr.Address, focus string) error {
	s := k.session(a)
	if s == nil || !s.Alive() {
		return fmt.Errorf("kernel: %s is not running", a)
	}
	k.queueCompact(a, focus, k.now())
	return nil
}

// compactCommand builds the exact line both compaction paths type, so the
// interactive caller (Compact) and the automated one (SystemCompact) can never
// disagree about what is typed. The focus comes from a calling bubble and is
// typed into another session: unsanitised it is a keystroke-injection path.
func compactCommand(focus string) string {
	cmd := "/compact"
	if focus = notify.Sanitize(strings.TrimSpace(focus)); focus != "" {
		cmd += " " + focus
	}
	return cmd
}

// WebhookFrom is the pseudo-address programmatic (webhook) messages arrive from.
// It is not a real bubble: no contacts point at it and it can't be replied to.
const WebhookFrom = addr.Address("webhook")

// WebhookURL returns a bubble's incoming-webhook URL, minting its secret token
// on first use (persisted, so the URL is stable across restarts).
func (k *Kernel) WebhookURL(a addr.Address) (string, error) {
	if k.WebhookBase == "" {
		return "", errors.New("kernel: webhook server not running (port busy or disabled)")
	}
	b, ok := k.Reg.Get(a)
	if !ok {
		return "", fmt.Errorf("kernel: no bubble at %s", a)
	}
	if b.WebhookToken == "" {
		k.Reg.SetWebhookToken(a, newWebhookToken())
		b, _ = k.Reg.Get(a)
	}
	return k.WebhookBase + "/w/" + b.WebhookToken, nil
}

// RotateWebhook revokes a bubble's current webhook URL and issues a fresh one.
func (k *Kernel) RotateWebhook(a addr.Address) (string, error) {
	if _, ok := k.Reg.Get(a); !ok {
		return "", fmt.Errorf("kernel: no bubble at %s", a)
	}
	k.Reg.SetWebhookToken(a, newWebhookToken())
	return k.WebhookURL(a)
}

// WebhookURLBy is WebhookURL with the fleet's ownership rule: `by` may fetch the
// webhook URL of itself or any bubble in its own subtree (root: anyone) — the
// same authority as edit/delete/schedule.
func (k *Kernel) WebhookURLBy(by, target addr.Address) (string, error) {
	if !k.canManage(by, target) {
		return "", ErrNotAllowed
	}
	return k.WebhookURL(target)
}

// RotateWebhookBy applies the same ownership rule to rotation.
func (k *Kernel) RotateWebhookBy(by, target addr.Address) (string, error) {
	if !k.canManage(by, target) {
		return "", ErrNotAllowed
	}
	return k.RotateWebhook(target)
}

// ResolveWebhookToken maps an incoming /w/<token> hit to its bubble.
func (k *Kernel) ResolveWebhookToken(tok string) (addr.Address, bool) {
	if b, ok := k.Reg.ByWebhookToken(tok); ok {
		return b.Addr, true
	}
	return "", false
}

// ControlWebhookURL returns the CONTROL webhook URL for a spawn-granted bubble —
// a distinct /c/<token> endpoint that runs fleet actions (spawn/delete/list) AS
// that bubble, governed by its own spawn capability. Denied for a bubble that
// cannot spawn, so only management-capable bubbles ever get a control surface.
func (k *Kernel) ControlWebhookURL(by addr.Address) (string, error) {
	if k.WebhookBase == "" {
		return "", errors.New("kernel: webhook server not running (port busy or disabled)")
	}
	if !k.Caps.CanSpawn(by) {
		return "", ErrNotAllowed
	}
	b, ok := k.Reg.Get(by)
	if !ok {
		return "", fmt.Errorf("kernel: no bubble at %s", by)
	}
	if b.ControlToken == "" {
		k.Reg.SetControlToken(by, newWebhookToken())
		b, _ = k.Reg.Get(by)
	}
	return k.WebhookBase + "/c/" + b.ControlToken, nil
}

// RotateControlWebhook revokes a bubble's control URL and issues a fresh one.
func (k *Kernel) RotateControlWebhook(by addr.Address) (string, error) {
	if !k.Caps.CanSpawn(by) {
		return "", ErrNotAllowed
	}
	if _, ok := k.Reg.Get(by); !ok {
		return "", fmt.Errorf("kernel: no bubble at %s", by)
	}
	k.Reg.SetControlToken(by, newWebhookToken())
	return k.ControlWebhookURL(by)
}

// ResolveControlToken maps an incoming /c/<token> hit to the bubble that acts as
// the caller — actions execute with this bubble's authority.
func (k *Kernel) ResolveControlToken(tok string) (addr.Address, bool) {
	if b, ok := k.Reg.ByControlToken(tok); ok {
		return b.Addr, true
	}
	return "", false
}

// WebhookDeliver files a PROGRAMMATIC message (from a script/cron/external
// service via the bubble's webhook URL) and wakes the target like any other
// delivery. source labels the sender for display ("webhook (ci)"); there is no
// reply grant — the recipient can tell it was a machine, and can't reply.
func (k *Kernel) WebhookDeliver(target addr.Address, source, subject, body string, urgent bool) (int, error) {
	if _, ok := k.Reg.Get(target); !ok {
		return 0, fmt.Errorf("kernel: no bubble at %s", target)
	}
	return k.deliverMessage(WebhookFrom, source, target, subject, body, 0, urgent, false), nil
}

// newWebhookToken returns an unguessable URL-safe secret.
func newWebhookToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x", b)
}

// canManage reports whether `by` may schedule/manage wakes for target: root
// anywhere, otherwise only itself or a bubble in its own subtree.
func (k *Kernel) canManage(by, target addr.Address) bool {
	return by == addr.Root || by == target || by.IsAncestorOf(target)
}

// ScheduleBy registers a durable wake: the daemon will deliver {subject, body}
// to target on the trigger, waking it if cold. `by` may schedule itself or a
// bubble it owns (root: anyone). Returns the schedule id.
func (k *Kernel) ScheduleBy(by, target addr.Address, subject, body string, trig sched.Trigger, urgent bool) (string, error) {
	if !k.canManage(by, target) {
		return "", ErrNotAllowed
	}
	if _, ok := k.Reg.Get(target); !ok {
		return "", fmt.Errorf("kernel: no bubble at %s", target)
	}
	sc := k.Sched.Add(k.clockNow(), by, target, subject, body, trig, urgent)
	return sc.ID, nil
}

// UnscheduleBy removes a schedule the caller is allowed to manage (it created it,
// or it owns/targets the bubble; root: any).
func (k *Kernel) UnscheduleBy(by addr.Address, id string) error {
	sc, ok := k.Sched.Get(id)
	if !ok {
		return fmt.Errorf("kernel: no schedule %s", id)
	}
	if by != sc.From && !k.canManage(by, sc.Target) {
		return ErrNotAllowed
	}
	k.Sched.Remove(id)
	return nil
}

// SchedulesFor returns the schedules the caller may see: ones it created or that
// target its subtree/itself (root sees all), each rendered for display.
func (k *Kernel) SchedulesFor(by addr.Address) []string {
	var out []string
	for _, sc := range k.Sched.All() {
		if by != sc.From && !k.canManage(by, sc.Target) {
			continue
		}
		out = append(out, fmt.Sprintf("[%s] -> %s %q (%s) next %s", sc.ID, sc.Target, sc.Subject, sc.Trigger.String(), sc.NextFire.Format("Jan 2 15:04")))
	}
	sort.Strings(out)
	return out
}

// newMuteID mints a short mute-rule id, matching the "s-<hex>" style used for
// schedule ids (internal/sched.newID) so ids across the kernel look uniform.
func newMuteID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("m-%x", b)
}

// MuteBy declares a mute predicate for `by`'s own inbox: inbound traffic
// matching it is noise, and the kernel stops waking `by` for it (the message
// still lands in the inbox — inbox() still shows it). A bubble may only mute
// its own traffic; there is no target/cross-bubble muting. window is
// required and must parse to a positive duration; ttl is optional ("" =
// never expires). The rule is validated via notify.CompileRule BEFORE it is
// stored, so a bad regex is rejected with its raw parse error (never stored)
// instead of silently matching nothing (or everything) later.
func (k *Kernel) MuteBy(by addr.Address, source, subjectRe, bodyRe, window, ttl string) (string, error) {
	win, err := time.ParseDuration(window)
	if err != nil {
		return "", fmt.Errorf("kernel: invalid window %q: %w", window, err)
	}
	if win <= 0 {
		return "", fmt.Errorf("kernel: window must be positive, got %s", win)
	}
	var ttlDur time.Duration
	if ttl != "" {
		ttlDur, err = time.ParseDuration(ttl)
		if err != nil {
			return "", fmt.Errorf("kernel: invalid ttl %q: %w", ttl, err)
		}
	}

	r := notify.Rule{
		ID:        newMuteID(),
		Source:    source,
		SubjectRe: subjectRe,
		BodyRe:    bodyRe,
		Window:    win,
		TTL:       ttlDur,
		Created:   k.clockNow(),
	}

	// Build a RuleSet from the bubble's existing stored rules and let
	// RuleSet.Add be the single authority for BOTH compile validation and the
	// MaxRules cap, so this path can never drift from notify's policy (e.g.
	// if Add's ordering, dedup, or validation sequence ever changes).
	//
	// HAZARD -- DO NOT MOVE TTL EXPIRY INTO Add OR CompileRule. This loop
	// re-adds every STORED rule and the result is PERSISTED via SetMuteRules
	// below. Any check that makes Add reject a rule therefore DELETES that rule
	// from the registry, permanently and silently, the next time the bubble
	// calls mute(). Expiry is enforced in notify.Compiled.Match instead, where
	// an expired rule simply stops matching and stays on disk until an explicit
	// reaping step removes it.
	rs := notify.NewRuleSet()
	for _, existing := range k.Reg.MuteRules(by) {
		_ = rs.Add(existing) // already validated at creation time; safe to re-add
	}
	if err := rs.Add(r); err != nil {
		return "", err
	}
	k.Reg.SetMuteRules(by, rs.List())
	return r.ID, nil
}

// UnmuteBy removes one of `by`'s own mute rules by id.
func (k *Kernel) UnmuteBy(by addr.Address, id string) error {
	rules := k.Reg.MuteRules(by)
	for i, r := range rules {
		if r.ID == id {
			rules = append(rules[:i], rules[i+1:]...)
			k.Reg.SetMuteRules(by, rules)
			return nil
		}
	}
	return fmt.Errorf("kernel: no mute rule %s", id)
}

// ReapExpiredMutes removes every bubble's TTL-expired mute rules, returning how
// many it dropped. It exists so the periodic sweep never has to read the clock
// itself (and so a test can drive it through the kernel's injectable clock).
//
// It is pure bookkeeping: expired rules already stopped matching in
// notify.Compiled.Match, so no message's fate changes. It takes only the
// registry lock, briefly, and touches no session — no PTY write, no launch, no
// EnsureAlive.
func (k *Kernel) ReapExpiredMutes() int {
	return k.Reg.ReapExpiredMuteRules(k.clockNow())
}

// MutesFor renders `by`'s own mute rules for display.
func (k *Kernel) MutesFor(by addr.Address) []string {
	rules := k.Reg.MuteRules(by)
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		line := fmt.Sprintf("[%s] source=%q subject=%q body=%q window=%s", r.ID, r.Source, r.SubjectRe, r.BodyRe, r.Window)
		if r.TTL > 0 {
			line += fmt.Sprintf(" ttl=%s", r.TTL)
		}
		out = append(out, line)
	}
	return out
}

// FireDue delivers every schedule that has come due — waking each target via the
// normal delivery path (cold bubbles page in). Called on a short daemon tick.
func (k *Kernel) FireDue() {
	for _, sc := range k.Sched.Due(k.clockNow()) {
		if _, ok := k.Reg.Get(sc.Target); !ok {
			k.Sched.Remove(sc.ID) // target vanished — drop it
			continue
		}
		k.fileAndNotify(sc.From, sc.Target, sc.Subject, sc.Body, 0, sc.Urgent)
	}
}

// Introduce makes a and b mutual contacts. Root only. Both targets must exist —
// same check, same wording as IntroduceBy, so the two paths are indistinguishable
// to a caller. Without it root could mint a contact edge to an address that no
// longer exists, and the phantom would show up in contacts() as a reachable peer.
func (k *Kernel) Introduce(by, a, b addr.Address) error {
	if by != addr.Root {
		return ErrNotAllowed
	}
	if a == b { // same rejection as IntroduceBy: no self-edges
		return ErrNotAllowed
	}
	if _, ok := k.Reg.Get(a); !ok {
		return fmt.Errorf("kernel: no bubble at %s", a)
	}
	if _, ok := k.Reg.Get(b); !ok {
		return fmt.Errorf("kernel: no bubble at %s", b)
	}
	k.Caps.Introduce(a, b)
	return nil
}

// IntroduceBy lets a bubble introduce two bubbles it OWNS (both in its subtree)
// to each other, so its sub-workers can hand off directly instead of relaying
// through it. Root may introduce anyone; a non-root bubble is confined to its own
// descendants (the human stays the gate for cross-tree links). Both targets must
// exist.
func (k *Kernel) IntroduceBy(by, a, b addr.Address) error {
	if a == b {
		return ErrNotAllowed
	}
	if _, ok := k.Reg.Get(a); !ok {
		return fmt.Errorf("kernel: no bubble at %s", a)
	}
	if _, ok := k.Reg.Get(b); !ok {
		return fmt.Errorf("kernel: no bubble at %s", b)
	}
	if by != addr.Root && (!by.IsAncestorOf(a) || !by.IsAncestorOf(b)) {
		return ErrNotAllowed
	}
	k.Caps.Introduce(a, b)
	return nil
}

// BroadcastBy files a message to every descendant of by (its whole subtree) in
// one call — for fleet-wide notices to the workers you own. Authorized by
// ownership: no per-recipient contact check (the subtree is yours). Each
// recipient can reply to you. Returns how many bubbles it reached.
func (k *Kernel) BroadcastBy(by addr.Address, subject, body string, urgent bool) int {
	var targets []addr.Address
	for _, b := range k.Reg.All() {
		if by.IsAncestorOf(b.Addr) {
			targets = append(targets, b.Addr)
		}
	}
	for _, t := range targets {
		k.fileAndNotify(by, t, subject, body, 0, urgent)
	}
	return len(targets)
}

// Spawn creates a child bubble under by, launches its session, and wires
// delivery so messages to it are injected into the session. Fresh bubbles
// know only root.
func (k *Kernel) Spawn(by addr.Address, persona, dir string, opts runner.SpawnOpts) (addr.Address, error) {
	return k.SpawnUnder(by, by, persona, dir, opts)
}

// SpawnUnder is like Spawn but places the child under an explicit parent in the
// tree. `by` is the authority (its spawn capability is checked/consumed); parent
// is where the child is attached. The human dashboard spawns with by=root and
// parent=the selected bubble, so root can create a child anywhere.
func (k *Kernel) SpawnUnder(by, parent addr.Address, persona, dir string, opts runner.SpawnOpts) (addr.Address, error) {
	if !k.Caps.CanSpawn(by) {
		return "", ErrNotAllowed
	}
	if err := k.Caps.ConsumeSpawn(by); err != nil {
		return "", err
	}
	b := k.Reg.Add(parent, persona, dir)
	// Through the mutators, not the returned pointer: Add has ALREADY published
	// the bubble into the registry map, so a concurrent All()/Children() sweep
	// (the persist loop, the dashboard render) can be walking it while these
	// three fields are set. Writing them raw is a data race on a bubble that is
	// already visible to the fleet.
	k.Reg.SetName(b.Addr, opts.Name)
	k.Reg.SetModel(b.Addr, opts.Model)
	k.Reg.SetGoal(b.Addr, opts.Goal)
	// Lazy launch: NO session id and NO process yet. The bubble is a cold record
	// (0 RAM) until first used — a dive, a message, or a loop trigger pages it in
	// via EnsureAlive. So you can spawn hundreds and only the touched ones run.
	k.Caps.AddContact(b.Addr, addr.Root) // every bubble can reach root
	k.Caps.AddContact(b.Addr, parent)    // the child can reach its spawner (report progress, ask questions)
	k.Caps.AddContact(parent, b.Addr)    // the parent can reach its child

	// Spawn-ability grant. Root grants explicitly (opts.GrantSpawn => depth 1: the
	// child may spawn, but its own children may not). A non-root spawner can only
	// pass down depth-1, so a depth-1 bubble's children get nothing — an AI can
	// never hand its spawn grant to its children.
	if by == addr.Root {
		if opts.GrantSpawn {
			k.Caps.GrantSpawnDepth(b.Addr, 1)
		}
	} else if d := k.Caps.SpawnDepth(by); d > 1 {
		k.Caps.GrantSpawnDepth(b.Addr, d-1)
	}
	k.SeedBrain(b.Addr) // guaranteed private brain skeleton, keyed by address (workspaces may be shared)

	// Durability gate. Everything above is IN MEMORY ONLY: before this, a spawn
	// returned an address the instant Reg.Add ran, and whether that address ever
	// reached disk depended on which caller happened to persist afterwards — the
	// TUI paths did, the IPC handler the spawn() tool uses did not. Bubbles that
	// existed long enough to appear in contacts() and receive mail then vanished
	// on reload. So persist HERE, synchronously, and let the address out only
	// once it is durable. No lock is held across the hook: it does file I/O.
	if k.Persist != nil {
		if err := k.Persist(); err != nil {
			// Roll back in reverse order, so a failed spawn leaves nothing
			// behind — no half-bubble a later sweep could trip over. Purge drops
			// the child's own contacts, every edge pointing AT it, and its
			// spawn-depth grant in one pass.
			k.Caps.Purge(b.Addr) // includes the parent -> child edge granted above
			k.Reg.Remove(b.Addr)
			k.Caps.RefundSpawn(by) // the quota was consumed for a bubble that does not exist
			// The brain folder is deliberately left: SeedBrain is idempotent and
			// never reuses an address (Add's sequence only moves forward), so an
			// orphan folder is inert, while deleting one is destructive I/O on a
			// path we may not own.
			return "", fmt.Errorf("kernel: spawn not persisted, rolled back: %w", err)
		}
	}
	return b.Addr, nil
}

// resumeLost reports whether a --resume launch failed because claude has no
// record of the session id (it prints "No conversation found ..."). Detected
// from the session's recent output so we can fall back to a fresh session
// instead of leaving the bubble stuck on the error.
func resumeLost(s runner.Session) bool {
	return strings.Contains(s.RecentOutput(), "No conversation found")
}

// resumeProbeWindow bounds how long resumeHealthy waits for a doomed --resume to
// reveal itself. A doomed resume prints "No conversation found" and exits ~1.4s
// after launch (a LOCAL session-file check, so it's stable — not affected by the
// network or a compression proxy). The old single 800ms sleep raced ahead of
// that error and handed back the dying session; we poll the window instead and
// bail the instant the resume fails. A healthy resume waits out the window (a
// background wake path, not keystroke latency) — correctness over ~1.7s.
const resumeProbeWindow = 2500 * time.Millisecond

// resumeHealthy reports whether a freshly-resumed session came up on the real
// conversation. It polls (rather than sleeping once) so it heals regardless of
// how long claude takes to print "No conversation found" — the bug that left
// bubbles stuck on that error. RelaunchProbe <= 0 (tests) skips the wait.
func (k *Kernel) resumeHealthy(sess runner.Session) bool {
	if k.RelaunchProbe <= 0 {
		return sess.Alive() && !resumeLost(sess)
	}
	deadline := time.Now().Add(resumeProbeWindow)
	for time.Now().Before(deadline) {
		if resumeLost(sess) || !sess.Alive() {
			return false // doomed resume revealed itself — heal to a fresh session
		}
		time.Sleep(150 * time.Millisecond)
	}
	return sess.Alive() && !resumeLost(sess)
}

// newSessionID returns a random UUIDv4 string for tagging a claude session.
func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// CreateGroup records a named grouping. If introduceAll, every member becomes a
// mutual contact of every other (otherwise grouping shares no contacts).
func (k *Kernel) CreateGroup(name string, members []addr.Address, introduceAll bool) {
	k.Groups.Create(name, members)
	if introduceAll {
		for i := 0; i < len(members); i++ {
			for j := i + 1; j < len(members); j++ {
				k.Caps.Introduce(members[i], members[j])
			}
		}
	}
}

// AttachGroupSession spawns a coordinator bubble for the group (a normal
// root-child bubble) and gives it every member as a contact, so the group
// session can message all members. Returns its address.
func (k *Kernel) AttachGroupSession(name, dir string, opts runner.SpawnOpts) (addr.Address, error) {
	g, ok := k.Groups.Get(name)
	if !ok {
		return "", ErrNotAllowed
	}
	a, err := k.SpawnUnder(addr.Root, addr.Root, "#"+name, dir, opts)
	if err != nil {
		return "", err
	}
	for _, m := range g.Members {
		k.Caps.AddContact(a, m) // the group session can reach each member
	}
	k.Groups.SetSession(name, a)
	return a, nil
}

// DeleteBubble removes a bubble and its entire subtree: each session is killed
// and dropped from the registry, the sessions map, and any group membership.
// Root cannot be deleted. Returns the addresses removed (so callers can clear
// number-slots pointing at them).
func (k *Kernel) DeleteBubble(a addr.Address) []addr.Address {
	if a.IsRoot() {
		return nil
	}
	var victims []addr.Address
	var collect func(x addr.Address)
	collect = func(x addr.Address) {
		for _, c := range k.Reg.Children(x) {
			collect(c.Addr)
		}
		victims = append(victims, x)
	}
	collect(a)
	for _, v := range victims {
		_ = k.runner.Kill(v)
		k.Reg.Remove(v)
		k.sessions.Delete(v)
		k.Groups.PurgeMember(v)
		k.Caps.Purge(v)             // drop it from EVERY bubble's contacts, so no ghost lingers
		k.Sched.PurgeBubble(v)      // drop any wake schedules for/by it
		k.Tasks.PurgeParticipant(v) // cancel its open tasks / degrade tasks it verified
		k.revokeLinksTo(v)          // its address may be re-issued: the old URLs must die
		// Crash-loop state is per-address and nothing else clears it for a bubble
		// that is gone: SetEnabled and ClearRelaunchFailures are unreachable once
		// the registry entry is removed, and no relaunch can ever succeed to clear
		// it either. Left behind, the entry keeps RelaunchTroubles non-empty
		// forever, which paints the TUI's fleet-health panel red for a bubble that
		// no longer exists. Cleared for EVERY victim, not just the named address,
		// because the whole subtree is what the delete removes.
		k.ClearRelaunchFailures(v)
	}
	return victims
}

// DeleteBy is DeleteBubble with an authority check for agent callers: by may
// delete only bubbles in its OWN subtree (the ones it spawned, and theirs).
// Root passes unconditionally (the dashboard). Returns the removed addresses.
func (k *Kernel) DeleteBy(by, a addr.Address) ([]addr.Address, error) {
	if by != addr.Root && !by.IsAncestorOf(a) {
		return nil, ErrNotAllowed
	}
	if _, ok := k.Reg.Get(a); !ok {
		return nil, fmt.Errorf("kernel: no bubble at %s", a)
	}
	victims := k.DeleteBubble(a)
	if victims == nil { // root target
		return nil, ErrNotAllowed
	}
	return victims, nil
}

// EditBy updates a bubble's settings with the same subtree authority as
// DeleteBy: by may edit only its own descendants (root may edit any bubble).
// Empty fields are left unchanged. Name/model apply on the next page-in; a new
// description (charter) only matters if the bubble hasn't launched yet.
func (k *Kernel) EditBy(by, a addr.Address, name, model, description string) error {
	if by != addr.Root && !by.IsAncestorOf(a) {
		return ErrNotAllowed
	}
	b, ok := k.Reg.Get(a)
	if !ok {
		return fmt.Errorf("kernel: no bubble at %s", a)
	}
	oldModel := b.Model
	if name != "" {
		k.Reg.SetName(a, name)
	}
	if model != "" {
		k.Reg.SetModel(a, model)
	}
	if description != "" {
		k.Reg.SetGoal(a, description)
	}
	if model != "" && model != oldModel {
		k.RelaunchSession(a) // model is a launch flag — bounce so the change takes effect now
	}
	return nil
}

// DeleteGroup removes a group. If deleteMembers, each member bubble (and its
// subtree) is deleted too; otherwise only the grouping is removed and members
// live on. A coordinator session is always killed. Contacts are left intact.
func (k *Kernel) DeleteGroup(name string, deleteMembers bool) {
	g, ok := k.Groups.Get(name)
	if ok && deleteMembers {
		for _, m := range g.Members {
			k.DeleteBubble(m)
		}
	}
	if ok && g.Session != "" {
		_ = k.runner.Kill(g.Session)
		k.Reg.Remove(g.Session)
		k.sessions.Delete(g.Session)
	}
	k.Groups.Delete(name)
}

// StartRoot launches root's own claude session in dir if it isn't already
// running, so the operator can dive into a top-level agent. Idempotent.
func (k *Kernel) StartRoot(dir string) error {
	if k.session(addr.Root) != nil {
		return nil
	}
	if _, ok := k.Reg.Get(addr.Root); !ok {
		return nil
	}
	// One read into a local, then the local is what Launch gets: re-reading Dir
	// after setting it could hand the runner a directory another writer replaced
	// in between.
	rootDir, _ := k.Reg.Dir(addr.Root)
	if rootDir == "" {
		rootDir = dir
		k.Reg.SetDir(addr.Root, dir)
	}
	// One read into a local, as in ensureAlive: the resume flag and the id handed
	// to Launch must describe the same conversation.
	sid, _ := k.Reg.SessionID(addr.Root)
	if k.CurrentSessionID != nil { // resume the conversation root is actually on now
		if cur := k.CurrentSessionID(addr.Root); cur != "" {
			sid = cur
			k.Reg.RecordSessionID(addr.Root, cur) // launch path: must mark the fleet dirty
		}
	}
	resume := sid != "" // set => restored, resume its conversation
	if sid == "" {
		sid = newSessionID()
		k.Reg.RecordSessionID(addr.Root, sid) // launch path: must mark the fleet dirty
	}
	sess, err := k.runner.Launch(addr.Root, rootDir, runner.SpawnOpts{Persona: "root", SessionID: sid, Resume: resume})
	if err != nil {
		return err
	}
	k.setSession(addr.Root, sess)
	return nil
}

// sendToExt records a bubble's message to an outside agent and hands it to
// ExtSink. Nothing is typed into any session: the agent is not a bubble. The
// message is filed Read so it never counts as anyone's unread mail; the agent
// reads it through ExtThread (history) or the sink (stream / callback).
func (k *Kernel) sendToExt(from, to addr.Address, subject, body string, replyTo int) int {
	fromName := ""
	if b, ok := k.Reg.Get(from); ok {
		fromName = b.Label()
	}
	m := inbox.Message{From: from, FromName: fromName, To: to, Subject: subject, Body: body, ReplyTo: replyTo, Read: true}
	m.ID = k.Store.Append(m)
	if sink := k.ExtSink; sink != nil {
		sink(m)
	} else if k.Cost != nil {
		k.Cost.Add(from, costmeter.FNoticesSuppressed, 1)
	}
	return m.ID
}

// ExtDeliver files an outside agent's message to its one target bubble. It is
// urgent (wakes the bubble, so replies are timely) and grants the reply edge,
// so the bubble answers with an ordinary send to the agent's ext: address.
func (k *Kernel) ExtDeliver(from addr.Address, label string, target addr.Address, subject, body string) (int, error) {
	if !extlink.IsExt(from) {
		return 0, fmt.Errorf("kernel: %s is not an outside-agent address", from)
	}
	b, ok := k.Reg.Get(target)
	if !ok {
		return 0, fmt.Errorf("kernel: no bubble at %s", target)
	}
	if b.Disabled {
		return 0, ErrDisabled
	}
	return k.deliverMessage(from, label, target, subject, body, 0, true, true), nil
}

// ExtThread returns the conversation between an outside agent and its bubble,
// oldest first, keeping only messages with id > sinceID.
func (k *Kernel) ExtThread(ext addr.Address, sinceID int) []inbox.Message {
	all, _ := k.Store.Snapshot()
	var out []inbox.Message
	for _, m := range all {
		if m.ID > sinceID && (m.From == ext || m.To == ext) {
			out = append(out, m)
		}
	}
	return out
}

// ExtLinkTTLs are the expiry choices offered when minting an outside-agent
// link, in picker order; 0 means never. Default is ExtLinkTTLs[ExtLinkDefaultTTL].
var ExtLinkTTLs = []time.Duration{24 * time.Hour, 7 * 24 * time.Hour, 30 * 24 * time.Hour, 0}

// ExtLinkDefaultTTL indexes ExtLinkTTLs: 30 days.
const ExtLinkDefaultTTL = 2

// ExtLinkURL is the URL an outside agent uses for l ("" if no HTTP server).
func (k *Kernel) ExtLinkURL(l extlink.Link) string {
	if k.WebhookBase == "" {
		return ""
	}
	return k.WebhookBase + "/x/" + l.Token
}

// CreateExtLink mints a link from an outside agent to bubble target.
func (k *Kernel) CreateExtLink(target addr.Address, label string, ttl time.Duration) (extlink.Link, error) {
	if k.ExtLinks == nil {
		return extlink.Link{}, errors.New("kernel: external links are not enabled")
	}
	if target.IsRoot() {
		return extlink.Link{}, errors.New("kernel: links go to a bubble, not root")
	}
	if _, ok := k.Reg.Get(target); !ok {
		return extlink.Link{}, fmt.Errorf("kernel: no bubble at %s", target)
	}
	return k.ExtLinks.Create(target, label, ttl, k.clockNow()), nil
}

// RevokeExtLink disables a link at once and closes its open streams.
func (k *Kernel) RevokeExtLink(id string) bool {
	if k.ExtLinks == nil || !k.ExtLinks.Revoke(id) {
		return false
	}
	if k.ExtRevoked != nil {
		k.ExtRevoked(id)
	}
	if k.ExtPersist != nil {
		k.ExtPersist()
	}
	return true
}

// revokeLinksTo kills every link to bubble a (it is being deleted).
func (k *Kernel) revokeLinksTo(a addr.Address) {
	if k.ExtLinks == nil {
		return
	}
	for _, l := range k.ExtLinks.ForTarget(a) {
		k.RevokeExtLink(l.ID)
	}
}
