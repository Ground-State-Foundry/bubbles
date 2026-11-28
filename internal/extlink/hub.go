package extlink

import (
	"sync"

	"github.com/Sentinal-Glimpass/bubbles/internal/inbox"
)

// MaxStreams is how many live streams one link may hold; opening another
// closes the oldest.
const MaxStreams = 4

type sub struct {
	ch   chan inbox.Message
	once sync.Once
}

func (s *sub) close() { s.once.Do(func() { close(s.ch) }) }

// Hub fans a link's replies out to its open streams.
type Hub struct {
	mu   sync.Mutex
	subs map[string][]*sub
}

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{subs: map[string][]*sub{}} }

// Subscribe opens a stream for link id. The channel is closed when the stream
// is evicted (MaxStreams), the link is closed (CloseAll), or it falls too far
// behind; cancel releases it.
func (h *Hub) Subscribe(id string) (<-chan inbox.Message, func()) {
	s := &sub{ch: make(chan inbox.Message, 64)}
	h.mu.Lock()
	list := append(h.subs[id], s)
	if len(list) > MaxStreams {
		list[0].close()
		list = list[1:]
	}
	h.subs[id] = list
	h.mu.Unlock()
	return s.ch, func() { h.remove(id, s) }
}

func (h *Hub) remove(id string, s *sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.subs[id]
	for i, x := range list {
		if x == s {
			h.subs[id] = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(h.subs[id]) == 0 {
		delete(h.subs, id)
	}
	s.close()
}

// Publish sends m to every stream of link id without blocking. A stream whose
// buffer is full is closed; the client reconnects with Last-Event-ID and
// catches up from history.
func (h *Hub) Publish(id string, m inbox.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	keep := h.subs[id][:0]
	for _, s := range h.subs[id] {
		select {
		case s.ch <- m:
			keep = append(keep, s)
		default:
			s.close()
		}
	}
	h.subs[id] = keep
}

// CloseAll ends every stream of link id (revocation).
func (h *Hub) CloseAll(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.subs[id] {
		s.close()
	}
	delete(h.subs, id)
}

// Streams reports how many streams link id has open.
func (h *Hub) Streams(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs[id])
}
