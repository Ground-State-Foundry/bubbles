package kernel

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sentinal-Glimpass/bubbles/internal/addr"
	"github.com/Sentinal-Glimpass/bubbles/internal/extlink"
	"github.com/Sentinal-Glimpass/bubbles/internal/inbox"
	"github.com/Sentinal-Glimpass/bubbles/internal/runner"
)

func extKernel(t *testing.T) (*Kernel, *runner.FakeRunner, addr.Address) {
	t.Helper()
	fr := runner.NewFake()
	k := New(fr)
	k.RelaunchProbe = 0
	a, err := k.Spawn(addr.Root, "scout", t.TempDir(), runner.SpawnOpts{Persona: "scout"})
	if err != nil {
		t.Fatal(err)
	}
	return k, fr, a
}

// An outside agent's message lands in the bubble's inbox, wakes it, names the
// agent, and lets the bubble reply to that agent.
func TestExtDeliverWakesAndGrantsReply(t *testing.T) {
	k, _, a := extKernel(t)
	ext := addr.Address("ext:ab12cd34")
	if _, err := k.ExtDeliver(ext, "chatgpt-sam", a, "hi", "what is 2+2?"); err != nil {
		t.Fatal(err)
	}
	if !k.IsHot(a) {
		t.Fatal("an outside agent's message should wake the bubble")
	}
	in := k.Inbox(a)
	if len(in) != 1 || !strings.Contains(in[0], "ext:ab12cd34 (chatgpt-sam)") || !strings.Contains(in[0], "2+2") {
		t.Fatalf("inbox = %v", in)
	}
	if !k.Caps.CanSend(a, ext) {
		t.Fatal("bubble must be able to reply to the agent that messaged it")
	}
	if _, err := k.ExtDeliver(ext, "x", "0.999", "s", "b"); err == nil {
		t.Fatal("delivering to a missing bubble must fail")
	}
}

// The bubble's reply goes to the sink (callback/stream), not to any session,
// and stays in the thread for pull.
func TestReplyReachesHistoryWithoutListeners(t *testing.T) {
	k, fr, a := extKernel(t)
	ext := addr.Address("ext:ab12cd34")
	inID, _ := k.ExtDeliver(ext, "sam", a, "hi", "q")
	launches := len(fr.Launches)

	var mu sync.Mutex
	var got []inbox.Message
	k.ExtSink = func(m inbox.Message) { mu.Lock(); got = append(got, m); mu.Unlock() }
	outID, err := k.Send(a, ext, "re: hi", "4", inID, false)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(got) != 1 || got[0].ID != outID || got[0].Body != "4" || got[0].To != ext {
		t.Fatalf("sink got %+v", got)
	}
	mu.Unlock()
	if len(fr.Launches) != launches {
		t.Fatal("a reply to an outside agent must not launch anything")
	}

	k.ExtSink = nil // no listeners at all: still recorded
	if _, err := k.Send(a, ext, "more", "5", 0, false); err != nil {
		t.Fatal(err)
	}
	th := k.ExtThread(ext, 0)
	if len(th) != 3 || th[0].ID != inID || th[1].Body != "4" || th[2].Body != "5" {
		t.Fatalf("thread = %+v", th)
	}
	if after := k.ExtThread(ext, outID); len(after) != 1 || after[0].Body != "5" {
		t.Fatalf("since filter = %+v", after)
	}
}

// Review #1: deleting a bubble must kill its links — its address can be
// re-issued to a NEW bubble after a restart, and the old URL must not reach it.
func TestDeleteBubbleRevokesItsLinks(t *testing.T) {
	k, _, a := extKernel(t)
	k.ExtLinks = extlink.NewStore()
	l, err := k.CreateExtLink(a, "sam", 0)
	if err != nil {
		t.Fatal(err)
	}
	k.DeleteBubble(a)
	if _, ok := k.ExtLinks.Resolve(l.Token, time.Now()); ok {
		t.Fatal("link to a deleted bubble still resolves")
	}
}

// Review #5: a revoke is persisted synchronously, not left to the autosave.
func TestRevokePersistsImmediately(t *testing.T) {
	k, _, a := extKernel(t)
	k.ExtLinks = extlink.NewStore()
	l, _ := k.CreateExtLink(a, "sam", 0)
	saved := 0
	k.ExtPersist = func() { saved++ }
	if !k.RevokeExtLink(l.ID) || saved != 1 {
		t.Fatalf("revoke did not persist synchronously (saves=%d)", saved)
	}
}
