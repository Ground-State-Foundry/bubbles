# External agent links — design

Date: 2026-11-28. Status: proposed.

## Intent

Let any outside AI agent (Claude Desktop / claude.ai, ChatGPT, Claude Code, a
custom program) hold a conversation with **one chosen bubble** through a single
URL the operator hands out from the dashboard. Messaging is **fire-and-forget
in both directions**: the agent sends and moves on; when the bubble answers,
bubbles pushes the reply to the agent. Receiving replies is the agent's job,
following the published doc (`docs/EXTERNAL-AGENTS.md`).

## Goals

- One URL per (bubble, outside agent), created from the dashboard, with the
  expiry built in: 30 days by default; 1 day, 7 days, or never as options.
- Three ways to get replies, all on the same URL:
  - **A. Callback (push, primary)**: the agent registers an HTTPS endpoint;
    every bubble reply is POSTed there, HMAC-signed, retried on failure.
  - **B. Live stream (SSE)**: the agent holds a GET open and replies arrive
    on it as they are sent.
  - **C. Pull (history)**: the agent reads the conversation whenever it next
    runs. The only option for chat apps (Claude Desktop, ChatGPT chats).
- Works as a **remote MCP server** (Streamable HTTP) so chat apps add it as a
  custom connector with no code, and as **plain JSON/SSE** for programs.
- Revocable at any time from the dashboard; links survive daemon restarts.

## Non-goals

- No blocking "wait for reply" call (explicitly rejected: not realistic).
- No access to other bubbles, spawning, tasks, schedules or fleet topology.
- No OAuth (secret-in-URL, like existing webhooks). No CLI to mint links (v1:
  dashboard only).
- Does not start ngrok itself; it uses whatever public base the daemon has.

## Anti-goals (failure even if it "works")

- A leaked link exposes more than that one conversation.
- The callback becomes an SSRF hole into this EC2 host (metadata endpoint
  169.254.169.254, localhost services, private network).
- An expired or revoked link keeps working, including an already-open stream.
- Outside traffic can wedge the daemon (unbounded bodies, unbounded retries,
  unbounded open streams).

## Constraints (from the codebase)

- Existing HTTP server on port 3315 (`cmd/bubbles/webhook.go`), loopback by
  default; public via `--ngrok` / `--webhook-public` / `--webhook-base`.
  Its `WriteTimeout: 10s` would kill SSE: stream handlers must lift the
  deadline per request (`http.ResponseController.SetWriteDeadline`).
- Messages are `inbox.Message` in `k.Store`; `Send` requires `Caps.CanSend`;
  `deliverMessage(..., replyGrant=true)` adds the sender as a contact of the
  recipient, so a bubble can reply to whoever messaged it. Pseudo-addresses
  already exist (`webhook`); addresses are not parsed on the send path.
- Invariant: EVERY LOAD ABOVE EVERY BIND (`cmd/bubbles/app.go`) — the link
  store loads before the HTTP server binds.
- Every suppression path increments a costmeter counter.

## Approaches considered

1. **Remote MCP + plain JSON/SSE on the existing server (chosen).** One URL
   serves MCP for chat apps and REST/SSE for programs; callback push for
   fire-and-forget. Reuses port, tunnel, token style, inbox and reply grants.
2. **WebSocket endpoint.** Best for custom programs, but ChatGPT/Claude chat
   apps cannot open one, so it fails the "any Claude/ChatGPT" goal.
3. **Separate service / relay.** Extra process to run and secure, no gain on
   one machine.

The operator chose all three reply paths (A, B, C).

## Design

### Link record (`internal/extlink`)

```
Link { ID string        // short id, e.g. "k7hq2x"; address is "ext:"+ID
       Token string     // 32-byte random hex, the secret in the URL
       Target Address   // the one bubble it talks to
       Label string     // shown to the bubble as the sender's name
       Created, Expires time.Time   // Expires zero = never
       Revoked bool
       Callback string }            // set by the agent (A)
```

Persisted to `.bubbles/extlinks.json` (0600, atomic write, autosave like
tasks). `Resolve(token)` returns the link only if not revoked and not expired.

### Addressing

The outside agent is the pseudo-address `ext:<ID>` with `FromName = Label`.
Inbound messages are delivered with `replyGrant = true`, so the bubble gets
`ext:<ID>` as a contact and replies with its ordinary `send(to="ext:<ID>")`.
The bubble's notice reads `from ext:k7hq2x (chatgpt-sam)`.

### Kernel

- `ExtDeliver(link, subject, body)`: file inbound as from `ext:<ID>` to the
  target, **urgent** (wakes the bubble so replies are timely), reply grant.
- In `Send`: when `to` has prefix `ext:`, the message is appended to the store
  (for history) and handed to `k.ExtSink(msg)` instead of the notify path.
  `ExtSink` nil (tests, link store absent) → counted as suppressed.
- `ExtThread(id, sinceID)`: messages between `ext:<ID>` and its target, in
  order, after `sinceID`.

### HTTP surface (all under `/x/<token>`)

| Method & path | Purpose |
|---|---|
| `POST /x/<token>` | MCP Streamable HTTP (JSON-RPC: initialize, tools/list, tools/call, notifications → 202) |
| `GET /x/<token>` with `Accept: text/event-stream` | 405 — MCP clients parse that stream as JSON-RPC, so the reply stream lives only at `/events` (changed after review) |
| `POST /x/<token>/send` `{text, subject?}` | send (plain JSON) → `{ok, id}` |
| `GET /x/<token>/history?since=N` | pull (C) → `{messages:[...]}` |
| `POST /x/<token>/callback` `{url}` | set/clear callback (A) |
| `GET /x/<token>/events` | SSE stream (B), same as the GET above |

MCP tools offered: `send(text, subject?)`, `history(since?)`,
`set_callback(url)`, `about()` (bubble name, link expiry, how replies are
delivered). Unknown/expired/revoked token → 404 with no detail.

Limits: inbound body 64 KiB; reuse the per-token rate limiter; at most 4 open
SSE streams per link (oldest closed); streams re-check expiry/revocation every
30 s and close; SSE keep-alive comment every 25 s.

SSE event: `event: message`, `id: <msg id>`, `data: {id, from, subject, body,
ts}`. `Last-Event-ID` on reconnect replays anything newer from history.

### Callback push (A)

On each bubble → `ext:<ID>` message: POST JSON `{link, id, from, subject,
body, ts}` with headers `X-Bubbles-Timestamp: <unix>` and
`X-Bubbles-Signature: sha256=<hex HMAC-SHA256(token, timestamp + "." + body)>`.
Success = any 2xx within 10 s. Retries: 6 attempts, backoff 2 s → ~2 min,
then give up (log line + counter); the message stays in history (C).

Callback URL rules: `https://` only; the resolved IP must not be loopback,
private, link-local, CGNAT or unspecified — checked **at dial time** (custom
`DialContext`) so DNS rebinding cannot bypass it. A test-only env var allows
loopback.

### Dashboard

Key `L` on a bubble opens the **external links** dialog:

```
 External link for 0.5 (uniPipe)
 ───────────────────────────────────────────────
 Label:   chatgpt-sam_
 Expires: ‹ 30 days ›        (←/→: 1 day · 7 days · 30 days · never)
 enter: create   esc: close

 https://abc.ngrok.app/x/9f3c…e1   ← copied to clipboard (OSC 52)

 Active links
 ▸ claude-desktop   expires Dec 28   callback ✓   [r]evoke
   chatgpt-sam      never            —            [r]evoke
```

If the daemon has no public base, the dialog warns: "loopback only — start
bubbles with --ngrok to share outside this machine".

### Docs

`docs/EXTERNAL-AGENTS.md`: what a link is; adding it as a custom connector in
Claude Desktop / claude.ai, ChatGPT, Claude Code (`claude mcp add --transport
http`); curl examples; receiving replies by callback (with a signature
verification snippet), by SSE, by history; limits and security.

## Left to the builder

File layout inside `internal/extlink` and `cmd/bubbles`; exact backoff steps;
TUI rendering details; MCP `protocolVersion` negotiation (echo the client's
version when it is one we know, else ours).

## Calls made by Claude (operator to check)

- Inbound messages **wake** the bubble (urgent), for timely replies.
- `https`-only callbacks with private-address blocking.
- Tokens stored in plain text in `extlinks.json` (0600), like webhook tokens,
  so the dashboard can show a link again.
- Key `L` for the dialog.
