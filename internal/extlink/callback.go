package extlink

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"syscall"
	"time"
)

// Sign returns the X-Bubbles-Signature value for a callback body:
// "sha256=" + hex(HMAC-SHA256(token, "<ts>.<body>")).
func Sign(token string, ts int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte(strconv.FormatInt(ts, 10) + "."))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// Verify checks a signature the way a receiving agent should.
func Verify(token, ts string, body []byte, sig string) bool {
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	return hmac.Equal([]byte(Sign(token, n, body)), []byte(sig))
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// forbidden reports whether ip must never be a callback target: anything that
// reaches this host or its private network (the EC2 metadata endpoint
// 169.254.169.254 included). allowLoopback exempts loopback only (tests).
func forbidden(ip netip.Addr, allowLoopback bool) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() {
		return !allowLoopback
	}
	return ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || cgnat.Contains(ip)
}

// Pusher POSTs bubble replies to agents' callback URLs.
type Pusher struct {
	Client        *http.Client
	Backoff       []time.Duration // waits between attempts; attempts = len+1
	OnGiveUp      func(l Link, err error)
	allowLoopback bool
}

// NewPusher returns a pusher whose client refuses private destinations at
// dial time (so a name that resolves to a private IP is refused too).
// allowLoopback=true is for tests and local receivers only.
func NewPusher(allowLoopback bool) *Pusher {
	d := &net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("extlink: refusing callback to %s", address)
		}
		if forbidden(ap.Addr(), allowLoopback) {
			return fmt.Errorf("extlink: refusing callback to private address %s", ap.Addr())
		}
		return nil
	}}
	tr := &http.Transport{
		Proxy:               nil, // a proxy would dial on our behalf and dodge the check
		DialContext:         d.DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
	}
	return &Pusher{
		Client: &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // a redirect could point anywhere; don't follow
		}},
		Backoff:       []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second},
		allowLoopback: allowLoopback,
	}
}

// Validate checks a callback URL before it is accepted: https only (http
// allowed to loopback when the pusher allows loopback), and a literal IP host
// must not be private. Hostnames are re-checked when dialed.
func (p *Pusher) Validate(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("callback must be an absolute https:// URL")
	}
	host := u.Hostname()
	ip, ipErr := netip.ParseAddr(host)
	loop := (ipErr == nil && ip.Unmap().IsLoopback()) || host == "localhost"
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && p.allowLoopback && loop:
	default:
		return errors.New("callback must use https://")
	}
	if host == "localhost" && !p.allowLoopback {
		return errors.New("callback may not point at this machine")
	}
	if ipErr == nil && forbidden(ip, p.allowLoopback) {
		return errors.New("callback may not point at a private or local address")
	}
	return nil
}

// Push delivers payload to l.Callback in the background, retrying failures
// with p.Backoff. A 2xx response is success. It never blocks the caller.
func (p *Pusher) Push(l Link, payload []byte) {
	if l.Callback == "" {
		return
	}
	go func() {
		var last error
		for attempt := 0; attempt <= len(p.Backoff); attempt++ {
			if attempt > 0 {
				time.Sleep(p.Backoff[attempt-1])
			}
			if last = p.post(l, payload); last == nil {
				return
			}
		}
		if p.OnGiveUp != nil {
			p.OnGiveUp(l, last)
		}
	}()
}

func (p *Pusher) post(l Link, payload []byte) error {
	ts := time.Now().Unix()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, l.Callback, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "bubbles-extlink/1")
	req.Header.Set("X-Bubbles-Link", l.ID)
	req.Header.Set("X-Bubbles-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-Bubbles-Signature", Sign(l.Token, ts, payload))
	resp, err := p.Client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("callback answered %d", resp.StatusCode)
	}
	return nil
}
