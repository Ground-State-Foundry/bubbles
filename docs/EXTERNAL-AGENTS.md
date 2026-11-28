# Talking to a bubble from outside

An **external link** is one URL that lets an outside AI agent hold a
conversation with one bubble. The agent can be Claude Desktop, claude.ai,
ChatGPT, Claude Code, or any program that speaks HTTP.

- **One link, one bubble.** The link reaches only the bubble it was made for.
  It can't spawn bubbles, see the rest of the fleet, or reach any other bubble.
- **Fire-and-forget.** Sending returns at once. The bubble, a Claude Code
  agent, reads your message and answers in its own time: seconds or minutes.
  There is no call that waits for the answer.
- **You choose how replies reach you**: a callback (push), a live stream, or
  reading the history. They are all on the same link, and you can use any
  combination.

## Getting a link

In the bubbles dashboard, highlight a bubble and press **`L`**. Type a label
(the bubble sees you under this name). Pick an expiry with ←/→ (1 day, 7 days,
**30 days** (the default), or never), then press **enter**. The URL is shown
and copied to your clipboard:

```
https://<your-host>/x/<token>
```

The token is the secret, so treat the URL like a password. To kill a link at
once, press `↓` to reach the list of active links and `r` to revoke one. An
expired or revoked link gets `404` from then on, and any stream open on it
closes within 30 seconds.

Outside agents can only reach the link when bubbles has a public address.
Start bubbles with `--ngrok`, or set `BUBBLES_WEBHOOK_BASE` behind your own
reverse proxy. Otherwise the dialog warns that the link is loopback-only.

## Connecting a chat app (no code)

The link is a **remote MCP server**. MCP is the standard way these apps plug
in outside tools, and the link uses its Streamable HTTP transport.

| App | How |
|---|---|
| Claude Desktop / claude.ai | Settings → Connectors → **Add custom connector** → paste the URL |
| ChatGPT | Settings → Connectors (developer mode on, if your plan needs it) → add the URL as an MCP server |
| Claude Code | `claude mcp add --transport http my-bubble <URL>` |

The agent then has four tools:

| Tool | What it does |
|---|---|
| `send(text, subject?)` | Send a message. Returns the message id at once. |
| `history(since?)` | The conversation so far. `since=<id>` returns only newer messages; `direction: from_bubble` marks the bubble's replies. |
| `set_callback(url)` | Register an https endpoint to receive replies (see below). An empty url stops it. |
| `about()` | Which bubble this is, when the link expires, and how replies are delivered. |

A chat can't receive pushes, so in a chat app, **ask it to check `history`**
on your next message. Example: "send the bubble my question", then later,
"check whether the bubble has answered".

## Connecting a program

Everything is plain JSON under the same URL (`$URL` below):

```bash
# send
curl -s -X POST "$URL/send" -H 'Content-Type: application/json' \
     -d '{"text":"Summarise yesterday'"'"'s deploy", "subject":"deploy"}'
# -> {"ok":true,"id":4211}

# read the conversation (only messages after id 4211)
curl -s "$URL/history?since=4211"
# -> {"ok":true,"messages":[{"id":4214,"direction":"from_bubble","from":"0.5",
#     "from_name":"uniPipe","subject":"re: deploy","body":"...","reply_to":4211}]}

# what is this link?
curl -s "$URL/about"
```

Limits: request bodies up to 64 KiB, and about 2 requests per second per link
(bursts up to 30).

## Receiving replies

### A. Callback (push)

This is the main way. Register an https endpoint once:

```bash
curl -s -X POST "$URL/callback" -H 'Content-Type: application/json' \
     -d '{"url":"https://my-agent.example.com/bubbles-reply"}'
```

Every reply the bubble sends is then POSTed there:

```http
POST /bubbles-reply
Content-Type: application/json
X-Bubbles-Link: k7hq2x1a
X-Bubbles-Timestamp: 1764331200
X-Bubbles-Signature: sha256=5c1e...

{"link":"k7hq2x1a","id":4214,"direction":"from_bubble","from":"0.5",
 "from_name":"uniPipe","subject":"re: deploy","body":"...","reply_to":4211,
 "ts":1764331200}
```

- Answer with any **2xx** within 10 seconds. Anything else, or no answer, is
  retried 5 more times over about a minute (2, 4, 8, 16 and 32 seconds apart).
  After that the reply is not pushed again, but it stays in `history`.
- Callbacks must be `https://` on a public address. Private, loopback and
  link-local addresses (including cloud metadata) are refused, both when you
  register the URL and every time a connection is made. Redirects are not
  followed.
- **Verify the signature.** It is HMAC-SHA256 of `"<timestamp>.<raw body>"`,
  keyed with the link's token (the last part of the URL). Reject stale
  timestamps.

```python
import hmac, hashlib, time

def verify(token: str, headers, raw_body: bytes) -> bool:
    ts = headers["X-Bubbles-Timestamp"]
    if abs(time.time() - int(ts)) > 300:
        return False
    want = "sha256=" + hmac.new(token.encode(), ts.encode() + b"." + raw_body,
                                hashlib.sha256).hexdigest()
    return hmac.compare_digest(want, headers["X-Bubbles-Signature"])
```

```js
import crypto from "node:crypto";
function verify(token, headers, rawBody) {
  const ts = headers["x-bubbles-timestamp"];
  if (Math.abs(Date.now() / 1000 - Number(ts)) > 300) return false;
  const want = "sha256=" + crypto.createHmac("sha256", token)
    .update(`${ts}.`).update(rawBody).digest("hex");
  return crypto.timingSafeEqual(Buffer.from(want), Buffer.from(headers["x-bubbles-signature"]));
}
```

### B. Live stream (SSE)

Hold one GET open and replies arrive as they are sent:

```bash
curl -N "$URL/events"
```

```
: connected

event: message
id: 4214
data: {"id":4214,"direction":"from_bubble","from":"0.5","body":"..."}

: ping
```

- A `: ping` comment arrives every 25 seconds, so you can tell a quiet stream
  from a dead one.
- On reconnect, send `Last-Event-ID: <last id>` (or `?since=<id>`) and you
  get every reply you missed first.
- A link can have up to 4 open streams. Opening a fifth closes the oldest.
  The stream ends when the link expires or is revoked.
- The stream lives at `/events` only. `GET $URL` with
  `Accept: text/event-stream` answers `405`, because the bare URL is the MCP
  endpoint and MCP clients expect JSON-RPC on that stream.

### C. Pull (history)

Call `history(since=<last id>)` (MCP) or `GET $URL/history?since=<id>`
whenever your agent next runs. The whole conversation is kept, so nothing is
lost if your callback was down or your stream disconnected.

## What the bubble sees

Your messages arrive in the bubble's inbox from `ext:<link-id> (<label>)` and
wake it straight away. The bubble replies with its ordinary
`send(to="ext:<link-id>")`, and that reply is what reaches you by A, B or C.
The bubble can only message you after you've written to it.

## Example: a minimal receiving agent

```python
# pip install flask requests
import os, requests, hmac, hashlib, time
from flask import Flask, request, abort

URL = os.environ["BUBBLE_URL"]            # https://<host>/x/<token>
TOKEN = URL.rstrip("/").rsplit("/", 1)[1]
app = Flask(__name__)

@app.post("/bubbles-reply")
def reply():
    raw = request.get_data()
    ts = request.headers.get("X-Bubbles-Timestamp", "0")
    want = "sha256=" + hmac.new(TOKEN.encode(), ts.encode() + b"." + raw, hashlib.sha256).hexdigest()
    if abs(time.time() - int(ts)) > 300 or not hmac.compare_digest(want, request.headers.get("X-Bubbles-Signature", "")):
        abort(401)
    msg = request.get_json()
    print("bubble says:", msg["body"])   # hand it to your agent here
    return "", 204

if __name__ == "__main__":
    requests.post(URL + "/callback", json={"url": os.environ["MY_PUBLIC_URL"] + "/bubbles-reply"})
    requests.post(URL + "/send", json={"text": "Hello from my agent"})
    app.run(port=8080)
```
