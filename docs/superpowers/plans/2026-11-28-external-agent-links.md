# External Agent Links Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One dashboard-minted, expiring URL per (bubble, outside agent) that speaks remote MCP and plain JSON/SSE, with replies delivered by callback, SSE, or history.

**Architecture:** `internal/extlink` owns link records, expiry, persistence and callback delivery (signing, SSRF-safe dialing, retries). The kernel learns the `ext:<id>` pseudo-address (inbound urgent delivery with reply grant; outbound handed to a sink). `cmd/bubbles/extlink_http.go` mounts `/x/<token>` on the existing 3315 server. The TUI gets an `L` dialog.

**Tech Stack:** Go 1.25 stdlib (`net/http`, `crypto/hmac`, `http.ResponseController`), Bubbletea TUI.

**Spec:** `docs/superpowers/specs/2026-11-28-external-agent-links-design.md`

## Global Constraints

- Expiry options exactly: 1 day, 7 days, 30 days (default), never.
- Address form `ext:<ID>`; `FromName` = label.
- Inbound body ≤ 64 KiB; ≤ 4 SSE streams per link; stream recheck 30 s; keep-alive 25 s.
- Callback: `https` only; block loopback/private/link-local/CGNAT/unspecified at dial time; 6 attempts, 2 s doubling backoff; 10 s per attempt.
- Signature header `X-Bubbles-Signature: sha256=<hex HMAC-SHA256(token, timestamp + "." + body)>`, `X-Bubbles-Timestamp: <unix>`.
- Persistence `.bubbles/extlinks.json`, mode 0600, atomic write; loaded before the HTTP server binds.
- Unknown/expired/revoked token → 404, body reveals nothing.

## Review Focus

1. Link expires while an SSE stream is open → stream closes within 30 s (test: `TestStreamClosesOnRevoke`).
2. Callback URL resolving to 169.254.169.254 or 127.0.0.1 → refused at dial (test: `TestCallbackBlocksPrivateAddresses`).
3. Bubble replies while no stream and no callback → reply still in history (test: `TestReplyReachesHistoryWithoutListeners`).
4. Daemon restart → link and callback still work (test: `TestLinksPersistAcrossReload`).
5. MCP client sends a notification (no id) → 202, no body (test: `TestMCPNotificationAccepted`).

---

### Task 1: Link store (`internal/extlink/store.go`)

**Files:** Create `internal/extlink/store.go`, `internal/extlink/store_test.go`

**Interfaces — Produces:**
- `type Link struct { ID, Token, Label, Callback string; Target addr.Address; Created, Expires time.Time; Revoked bool }` and `func (l Link) Addr() addr.Address` (`"ext:"+ID`), `func (l Link) Live(now time.Time) bool`.
- `func NewStore() *Store`; `(*Store) Create(target addr.Address, label string, ttl time.Duration, now time.Time) Link` (ttl 0 = never); `Resolve(token string, now time.Time) (Link, bool)`; `ByID(id string) (Link, bool)`; `ForTarget(a addr.Address) []Link`; `Revoke(id string) bool`; `SetCallback(id, url string) bool`; `Version() int64`; `Save(path string) error`; `Load(path string) error`.
- `const AddrPrefix = "ext:"`; `func IsExt(a addr.Address) bool`; `func IDOf(a addr.Address) string`.

- [ ] Tests: create/resolve; expired resolves false; revoked resolves false; `TestLinksPersistAcrossReload` (save → new store → load → resolve OK, file mode 0600).
- [ ] Implement; run `go test ./internal/extlink`; commit.

### Task 2: Kernel `ext:` addressing

**Files:** Modify `internal/kernel/kernel.go`; Test `internal/kernel/extlink_test.go`

**Interfaces — Produces:**
- `func (k *Kernel) ExtDeliver(from addr.Address, label string, target addr.Address, subject, body string) (int, error)` — urgent, reply grant.
- `k.ExtSink func(m inbox.Message)` field; in `Send`, `extlink.IsExt(to)` → append to store, call sink (nil sink → `FNoticesSuppressed`), return id, no notify.
- `func (k *Kernel) ExtThread(ext addr.Address, sinceID int) []inbox.Message`.

- [ ] Tests: inbound lands in target inbox from `ext:x` and grants the reply contact; bubble `Send` to `ext:x` calls sink and does not touch sessions; `TestReplyReachesHistoryWithoutListeners`.
- [ ] Implement; run kernel tests; commit.

### Task 3: Callback delivery (`internal/extlink/callback.go`)

**Interfaces — Produces:** `type Pusher struct{ Client *http.Client; Backoff []time.Duration; Log func(string, ...any) }`; `func NewPusher(allowLoopback bool) *Pusher`; `(*Pusher) Push(l Link, payload []byte)` (async, retries); `func Sign(token string, ts int64, body []byte) string`; `func ValidateCallbackURL(u string) error`.

- [ ] Tests: signature verifies; retry until 2xx; gives up after 6; `TestCallbackBlocksPrivateAddresses` (dialer refuses 127.0.0.1 / 169.254.169.254 / 10.0.0.1); `http://` rejected.
- [ ] Implement (`net.Dialer.Control` checks the resolved IP); commit.

### Task 4: HTTP surface (`cmd/bubbles/extlink_http.go`)

**Interfaces — Consumes:** Tasks 1–3. **Produces:** `func mountExtLinks(mux *http.ServeMux, k *kernel.Kernel, links *extlink.Store, hub *extlink.Hub, pusher *extlink.Pusher, limiter *rateLimiter)`; `extlink.Hub` (`Subscribe(id) (<-chan inbox.Message, func())`, `Publish(id, m)`, cap 4 per id).

- [ ] Tests (httptest): REST send/history/callback; SSE receives a reply and honours `Last-Event-ID`; `TestStreamClosesOnRevoke`; MCP initialize/tools/list/tools/call send+history; `TestMCPNotificationAccepted`; bad token 404; 64 KiB limit.
- [ ] Implement; wire into `startWebhookServer`, `ExtSink` → hub + pusher, load/autosave in `app.go` (load above bind); commit.

### Task 5: Dashboard dialog + docs

**Files:** Modify `internal/tui/model.go`, `internal/tui/view.go`; Create `docs/EXTERNAL-AGENTS.md`; README link.

- [ ] Tests (teatest/model): `L` opens dialog; ←/→ cycles expiry 1d/7d/30d/never with 30d default; enter creates a link for that bubble; `r` revokes the highlighted one.
- [ ] Implement (OSC 52 copy; loopback warning when base is 127.0.0.1); write the doc; commit.

### Task 6: Verify and ship

- [ ] `go vet ./...`, `go test -race ./...` green.
- [ ] Live check: running daemon + real `curl` (send, SSE, callback to a local receiver with loopback allowed via test env), real `claude mcp add --transport http` listing the tools.
- [ ] Merge `--no-ff`, tag v0.6.0, push, install on this machine.
