// Package extlink lets an outside AI agent talk to one bubble through a single
// expiring URL. A Link is the secret (Token) plus what it may reach (Target).
// The agent appears to the fleet as the pseudo-address "ext:<ID>": it sends to
// its bubble, and the bubble replies with an ordinary send to that address.
// Replies reach the agent by callback push, a live SSE stream, or history.
//
// See docs/superpowers/specs/2026-11-28-external-agent-links-design.md.
package extlink

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
)

// AddrPrefix marks the pseudo-address of an outside agent.
const AddrPrefix = "ext:"

// IsExt reports whether a is an outside agent's pseudo-address.
func IsExt(a addr.Address) bool { return strings.HasPrefix(string(a), AddrPrefix) }

// IDOf returns the link id inside an ext: address ("" if a is not one).
func IDOf(a addr.Address) string {
	if !IsExt(a) {
		return ""
	}
	return strings.TrimPrefix(string(a), AddrPrefix)
}

// Link is one outside agent's door to one bubble.
type Link struct {
	ID       string       `json:"id"`
	Token    string       `json:"token"` // the secret in the URL
	Target   addr.Address `json:"target"`
	Label    string       `json:"label"`
	Created  time.Time    `json:"created"`
	Expires  time.Time    `json:"expires,omitempty"` // zero = never
	Revoked  bool         `json:"revoked,omitempty"`
	Callback string       `json:"callback,omitempty"` // set by the agent
}

// Addr is the pseudo-address the bubble sees this agent as.
func (l Link) Addr() addr.Address { return addr.Address(AddrPrefix + l.ID) }

// Live reports whether the link may be used at now.
func (l Link) Live(now time.Time) bool {
	return !l.Revoked && (l.Expires.IsZero() || now.Before(l.Expires))
}

// Store holds every link. Safe for concurrent use.
type Store struct {
	mu      sync.Mutex
	links   map[string]*Link  // by ID
	byToken map[string]string // sha256(token) -> ID
	version int64
}

// NewStore returns an empty store.
func NewStore() *Store { return &Store{links: map[string]*Link{}, byToken: map[string]string{}} }

// tokenKey indexes tokens by hash, so lookup is a map probe on a value the
// caller cannot steer byte-by-byte, not a string compare across every link.
func tokenKey(token string) string {
	h := sha256.Sum256([]byte(token))
	return string(h[:])
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Create mints a link to target. ttl 0 means it never expires.
func (s *Store) Create(target addr.Address, label string, ttl time.Duration, now time.Time) Link {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := &Link{Token: randHex(32), Target: target, Label: strings.TrimSpace(label), Created: now}
	for {
		l.ID = randHex(4)
		if _, taken := s.links[l.ID]; !taken {
			break
		}
	}
	if l.Label == "" {
		l.Label = "agent-" + l.ID
	}
	if ttl > 0 {
		l.Expires = now.Add(ttl)
	}
	s.links[l.ID] = l
	s.byToken[tokenKey(l.Token)] = l.ID
	s.version++
	return *l
}

// Resolve returns the live link holding token.
func (s *Store) Resolve(token string, now time.Time) (Link, bool) {
	if token == "" {
		return Link{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.links[s.byToken[tokenKey(token)]]
	if !ok || subtle.ConstantTimeCompare([]byte(l.Token), []byte(token)) != 1 || !l.Live(now) {
		return Link{}, false
	}
	return *l, true
}

// RevokeOrphans revokes every live link whose target fails exists; it returns
// how many it revoked. Run at startup, after the fleet is restored.
func (s *Store) RevokeOrphans(exists func(addr.Address) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, l := range s.links {
		if !l.Revoked && !exists(l.Target) {
			l.Revoked = true
			n++
		}
	}
	if n > 0 {
		s.version++
	}
	return n
}

// RevokeTarget revokes every link to a (its bubble was deleted).
func (s *Store) RevokeTarget(a addr.Address) int {
	return s.RevokeOrphans(func(t addr.Address) bool { return t != a })
}

// ByID returns a link by id, live or not.
func (s *Store) ByID(id string) (Link, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.links[id]
	if !ok {
		return Link{}, false
	}
	return *l, true
}

// ForTarget lists the non-revoked links to a, oldest first.
func (s *Store) ForTarget(a addr.Address) []Link {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Link
	for _, l := range s.links {
		if l.Target == a && !l.Revoked {
			out = append(out, *l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

// Revoke disables a link for good.
func (s *Store) Revoke(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.links[id]
	if !ok || l.Revoked {
		return false
	}
	l.Revoked = true
	s.version++
	return true
}

// SetCallback records (or, with "", clears) the agent's reply endpoint.
func (s *Store) SetCallback(id, url string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.links[id]
	if !ok {
		return false
	}
	l.Callback = url
	s.version++
	return true
}

// Version changes whenever the store does (drives autosave).
func (s *Store) Version() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// Save writes every link to path atomically, mode 0600 (it holds secrets).
func (s *Store) Save(path string) error {
	s.mu.Lock()
	all := make([]Link, 0, len(s.links))
	for _, l := range s.links {
		all = append(all, *l)
	}
	s.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return all[i].Created.Before(all[j].Created) })
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Load replaces the store's contents with path's. A missing file is empty.
func (s *Store) Load(path string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var all []Link
	if err := json.Unmarshal(b, &all); err != nil {
		// Never let the next save overwrite links we could not read: move the
		// file aside so the operator can recover it, and say where it went.
		bad := fmt.Sprintf("%s.bad-%d", path, time.Now().UnixNano())
		if rerr := os.Rename(path, bad); rerr != nil {
			return fmt.Errorf("%v; could not move it aside: %v", err, rerr)
		}
		return fmt.Errorf("%v; unreadable file moved to %s", err, bad)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.links = map[string]*Link{}
	s.byToken = map[string]string{}
	for i := range all {
		l := all[i]
		s.links[l.ID] = &l
		s.byToken[tokenKey(l.Token)] = l.ID
	}
	return nil
}
