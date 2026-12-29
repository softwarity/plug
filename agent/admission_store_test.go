package agent

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// gatedStore is a store whose writes wait at a gate while it is shut: a
// Secret patched over a slow API, a Swarm config being rotated.
type gatedStore struct {
	memStore
	gmu     sync.Mutex
	gate    chan struct{} // nil: writes go through
	waiting chan struct{} // signalled when a write reaches the gate
	saveErr error
}

func (g *gatedStore) shut() {
	g.gmu.Lock()
	g.gate, g.waiting = make(chan struct{}), make(chan struct{}, 8)
	g.gmu.Unlock()
}

func (g *gatedStore) open() {
	g.gmu.Lock()
	gate := g.gate
	g.gate = nil
	g.gmu.Unlock()
	if gate != nil {
		close(gate)
	}
}

func (g *gatedStore) save(b []byte) error {
	g.gmu.Lock()
	gate, waiting, err := g.gate, g.waiting, g.saveErr
	g.gmu.Unlock()
	if err != nil {
		return err
	}
	if gate != nil {
		waiting <- struct{}{}
		<-gate
	}
	return g.memStore.save(b)
}

func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s was still waiting after %v", what, d)
	}
}

// An agent that admits by approval keeps its own key where it keeps its
// members, so it is the same agent after a restart: a client's pin then means
// something, and strict pinning no longer refuses every redeploy. A store that
// is lost takes the key with the members. And the key never leaves through a
// verb. Would have caught: the key read from a file of the container, new at
// every start.
func TestAnInviteAgentKeepsItsKeyWithItsMembers(t *testing.T) {
	store := &memStore{}
	first, err := newTestInviteHost(t, store).HostKey()
	if err != nil {
		t.Fatal(err)
	}
	// The agent restarts on the same store.
	h := newTestInviteHost(t, store)
	again, err := h.HostKey()
	if err != nil {
		t.Fatal(err)
	}
	if ssh.FingerprintSHA256(first.PublicKey()) != ssh.FingerprintSHA256(again.PublicKey()) {
		t.Fatal("the agent came back with another host key although its members were kept")
	}
	// A roster written without the key (an older agent ran on this store for
	// a while) does not take it out of a running agent's hands.
	h.mu.Lock()
	h.r.HostKey = ""
	if err := h.write(); err != nil {
		t.Fatal(err)
	}
	h.mu.Unlock()
	if !strings.Contains(store.text(), "host_key") {
		t.Fatal("a write of the roster dropped the host key from the store")
	}
	// Another store, another agent.
	other, err := newTestInviteHost(t, &memStore{}).HostKey()
	if err != nil {
		t.Fatal(err)
	}
	if ssh.FingerprintSHA256(other.PublicKey()) == ssh.FingerprintSHA256(first.PublicKey()) {
		t.Fatal("two agents with separate members share a host key")
	}

	// What a member can read through the verbs never carries it.
	addr := startServer(t, h)
	key, _ := newTestKey(t)
	cl, err := join(t, addr, key, &admissionClient{name: "francois@mac"})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for _, verb := range []string{"members", "requests"} {
		if out := run(t, cl, verb); strings.Contains(out, "PRIVATE KEY") || strings.Contains(out, "host_key") {
			t.Fatalf("%s gave the agent's own key away: %q", verb, out)
		}
	}
}

// A store that cannot be written does not keep the agent from starting: it
// serves with a key for this run, as it always did.
func TestAHostKeyThatCannotBeKeptStillServes(t *testing.T) {
	store := &gatedStore{saveErr: errors.New("forbidden")}
	h := newTestInviteHost(t, store)
	if _, err := h.HostKey(); err != nil {
		t.Fatalf("an agent whose store refuses a write must still have a key: %v", err)
	}
}

// A member is not kept waiting behind the store. A key nobody knows is a
// request to record, and the record was written with the lock every login
// takes: whoever can reach the port could keep the members out for as long as
// they kept presenting keys. The note is now saved on its own time, and a
// decision made meanwhile still ends up in the store, never under the older
// note. Would have caught: h.write() under h.mu in admit and Verify.
func TestAMemberNeverWaitsBehindAStrangersRequest(t *testing.T) {
	store := &gatedStore{}
	h := newTestInviteHost(t, store)
	_, alicePub := newTestKey(t)
	if a := h.admit(alicePub, "alice@laptop", "192.0.2.10"); !a.ok {
		t.Fatalf("the first key must become the first member: %+v", a)
	}

	store.shut()
	_, strangerPub := newTestKey(t)
	within(t, 2*time.Second, "the stranger's own refusal", func() {
		if a := h.admit(strangerPub, "mallory@box", "192.0.2.66"); a.ok {
			t.Error("a key nobody accepted was let in")
		}
	})
	<-store.waiting // the note is at the store's door, and stays there

	within(t, 2*time.Second, "a member's login", func() {
		if _, ok := h.Verify(alicePub); !ok {
			t.Error("the member was refused")
		}
	})

	// A decision while the note is still being saved.
	decided := make(chan error, 1)
	go func() {
		h.mu.Lock()
		h.r.Members = append(h.r.Members, rosterMember{Name: "bob@desk", Fingerprint: "SHA256:bob"})
		err := h.write()
		h.mu.Unlock()
		decided <- err
	}()
	store.open()
	if err := <-decided; err != nil {
		t.Fatal(err)
	}
	settled(t, h)
	r := store.roster(t)
	if r.member("SHA256:bob") == nil {
		t.Fatalf("the decision is not in the store: an older note was written over it (%+v)", r.Members)
	}
	if len(r.Requests) != 1 || r.Requests[0].Name != "mallory@box" {
		t.Fatalf("the request was lost: %+v", r.Requests)
	}
}

// The order of saves is the order the roster was read in, whatever order they
// reach the store in.
func TestAnOlderRosterIsNeverSavedOverALaterOne(t *testing.T) {
	store := &memStore{}
	h := newTestInviteHost(t, store)
	h.mu.Lock()
	h.r.Members = []rosterMember{{Name: "alice@laptop", Fingerprint: "SHA256:alice"}}
	older, olderSeq, _ := h.snapshot()
	h.r.Members = append(h.r.Members, rosterMember{Name: "bob@desk", Fingerprint: "SHA256:bob"})
	later, laterSeq, _ := h.snapshot()
	h.mu.Unlock()

	if err := h.save(later, laterSeq); err != nil {
		t.Fatal(err)
	}
	if err := h.save(older, olderSeq); err != nil {
		t.Fatal(err)
	}
	if r := store.roster(t); r.member("SHA256:bob") == nil {
		t.Fatalf("the older roster went over the later one: %+v", r.Members)
	}
}
