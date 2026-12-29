package agent

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureGC stands a log in for the embedder's and returns what the sweep
// said through it.
func captureGC(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var said []string
	logf := func(f string, a ...any) {
		mu.Lock()
		said = append(said, fmt.Sprintf(f, a...))
		mu.Unlock()
	}
	gcLog.Store(&logf)
	t.Cleanup(func() { gcLog.Store(nil) })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), said...)
	}
}

// A change with no path is a receipt somebody rewrote, not one plug wrote. It
// names nothing and is skipped: slicing it was a panic in the pass that puts
// every workload back. Would have caught: s.Path[:len(s.Path)-1] unguarded.
func TestAChangeWithNoPathNamesNothing(t *testing.T) {
	var s standinChange
	c := map[string]any{"image": "example/app:1"}
	if s.at(c) != nil || s.key() != "" {
		t.Fatalf("a change with no path named something: %v %q", s.at(c), s.key())
	}
	if s.holds(c) {
		t.Fatal("a change with no path was read as still in place")
	}
}

// What runs on the stand-ins' timer has nothing above it to stop a panic: it
// used to end the agent, every session with it, each time one workload's
// receipt could not be read. It is said, in the embedder's log when there is
// one, and the process goes on. Without the recover this test does not fail,
// it takes the test binary down, which is the bug. Would have caught: a bare
// captureVerb in time.AfterFunc, and gcNote writing to stderr whatever the
// embedder had asked.
func TestAPanicOnTheStandinTimerIsSaidAndSurvived(t *testing.T) {
	said := captureGC(t)
	ran := make(chan struct{})
	standinLater(time.Millisecond, func() {
		defer close(ran)
		var receipt map[string]any
		receipt["names"] = 1 // a nil map: any panic that is not a verb's ending
	})
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the timer never ran")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range said() {
			if strings.HasPrefix(line, "gc: ") && strings.Contains(line, "did not finish") {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the panic was not reported in the embedder's log: %v", said())
}

// A takeover that fails halfway starts again what it had stopped. When one of
// those does not start, the signpost stays: its label is the only record that
// a session stopped that container, and the sweep restores from it. It used to
// be removed whatever the restarts had answered. Would have caught: the
// DELETE after restarts whose errors were dropped.
func TestAFailedTakeoverKeepsItsReceiptWhenItCannotUndoItself(t *testing.T) {
	for _, c := range []struct {
		name         string
		startRefused bool
	}{
		{"the first container starts again", false},
		{"the first container does not start again", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fe := newFakeEngine(t)
			self := composeAgent(fe)
			labels := map[string]string{"com.docker.compose.service": "web", "com.docker.compose.project": "shop"}
			one := fe.addContainer("shop-web-1", true, labels, map[string][]string{"shop_default": {"web"}})
			two := fe.addContainer("shop-web-2", true, labels, map[string][]string{"shop_default": {"web"}})
			liveSessions(t)

			stops := 0
			fe.refuseWith(func(method, path string) (int, string) {
				switch {
				case method == "POST" && strings.HasSuffix(path, "/stop"):
					if stops++; stops == 2 {
						return 500, "the engine would not stop it"
					}
				case method == "POST" && strings.HasSuffix(path, "/start") &&
					(strings.Contains(path, one.ID) || strings.Contains(path, two.ID)) && c.startRefused:
					return 500, "the engine would not start it"
				}
				return 0, ""
			})
			said := verbReply(t, func() { containerServe("web", []portPair{{cluster: "80", agent: "41017"}}, self) })
			fe.refuseWith(nil)
			if !strings.HasPrefix(said, "error: parking") {
				t.Fatalf("the takeover answered %q", said)
			}
			sp := fe.container(signpostName("web"))
			stopped := 0
			for _, id := range []string{one.ID, two.ID} {
				if !fe.container(id).Running {
					stopped++
				}
			}
			if !c.startRefused {
				if sp != nil || stopped != 0 {
					t.Fatalf("a takeover that undid itself left the signpost (%v) or %d container(s) stopped", sp != nil, stopped)
				}
				return
			}
			if stopped != 1 {
				t.Fatalf("%d containers are stopped, the case is one that would not start again", stopped)
			}
			if sp == nil {
				t.Fatal("a container this takeover stopped is still stopped and the signpost that records it was removed")
			}
			if !strings.Contains(said, "could not be started again") {
				t.Errorf("the answer does not say a container stayed stopped: %q", said)
			}
		})
	}
}

// The owner of a name on Swarm is the service a takeover scales to zero, so it
// is not guessed. When a network of the agent could not be read, every service
// of the cluster was taken to share one with it: a service of another stack
// answering to the name became "the owner". An unread network is an error, as
// an unanswered list is. Would have caught: scoped = false as a fallback.
func TestSwarmDoesNotGuessTheOwnerWhenItsNetworkCannotBeRead(t *testing.T) {
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	fe.addNetwork("other_net", "overlay", false)
	fe.addService("other_web", nil, 3, map[string][]string{"other_net": {"web"}})

	own, err := swarmNameOwner("web", self)
	if err != nil || own != nil {
		t.Fatalf("a service on a network the agent is not on was found as the owner: %+v %v", own, err)
	}
	fe.refuseWith(func(method, path string) (int, string) {
		if method == "GET" && strings.HasPrefix(path, "/networks/") {
			return 500, "the manager is busy"
		}
		return 0, ""
	})
	own, err = swarmNameOwner("web", self)
	if own != nil {
		t.Fatalf("with its network unread, the agent took %s of another stack as the owner of the name", own.name)
	}
	if err == nil {
		t.Fatal("a network that could not be read was passed over in silence")
	}
}

// The tail keeps the last bytes written, whatever the sizes of the writes, and
// costs nothing once its buffer is there: it sits on every byte a download
// sends. Compared against the plain definition (everything, cut to the last
// max). Would have caught: append-then-slice, which allocated nearly four
// times what passed through.
func TestTheTailWriterKeepsTheTailAndAllocatesNothing(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	const max = 64
	tw := &tailWriter{max: max}
	var all []byte
	for i := 0; i < 2000; i++ {
		p := make([]byte, rnd.Intn(3*max))
		rnd.Read(p)
		if n, err := tw.Write(p); n != len(p) || err != nil {
			t.Fatalf("Write returned %d, %v for %d bytes", n, err, len(p))
		}
		all = append(all, p...)
		want := all
		if len(want) > max {
			want = want[len(want)-max:]
		}
		if !bytes.Equal(tw.buf, want) {
			t.Fatalf("after write %d of %d bytes the tail is wrong", i, len(p))
		}
	}
	chunk := make([]byte, 20)
	if allocs := testing.AllocsPerRun(200, func() { _, _ = tw.Write(chunk) }); allocs != 0 {
		t.Fatalf("a write through the tail allocates (%v per write)", allocs)
	}
}

// A frame's size is read off the stream. Four bytes saying four gigabytes were
// allocated as read, before any of them had arrived.
func TestADockerFrameThatClaimsTooMuchIsRefused(t *testing.T) {
	var h [8]byte
	h[0] = 1
	binary.BigEndian.PutUint32(h[4:], 0xFFFFFFFF)
	if _, _, err := demuxDocker(bytes.NewReader(h[:])); err == nil {
		t.Fatal("a frame of four gigabytes was accepted")
	}
	// A frame of an ordinary size still reads.
	binary.BigEndian.PutUint32(h[4:], 5)
	out, _, err := demuxDocker(bytes.NewReader(append(h[:], "hello"...)))
	if err != nil || string(out) != "hello" {
		t.Fatalf("an ordinary frame read %q, %v", out, err)
	}
}
