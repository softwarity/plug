package agent

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A name whose signpost is ALREADY being removed when its session asks for
// the name again. A session that had just reconnected to an agent frozen for
// thirty seconds was refused with "restoring what the previous vip session
// parked: removal of container plug-sp-vip is already in progress": the
// agent's own sweep, overdue at the thaw, was removing the signpost of the
// port that had died, the verb asked Docker to remove it too, Docker answered
// with a conflict, and the conflict was reported as a failure. The name then
// stayed gone until the session's next reconnect.
//
// The removal in progress is the outcome asked for: it is waited for.
func TestANameIsFreedWhenItsSignpostIsAlreadyBeingRemoved(t *testing.T) {
	fe := newFakeEngine(t)
	sp := fe.addContainer(signpostName("vip"), true, map[string]string{signpostLabel: "1", signpostNameLabel: "vip"}, nil)
	var asked atomic.Int32
	fe.refuseWith(func(method, path string) (int, string) {
		if method == "DELETE" && path == "/containers/"+signpostName("vip") && asked.Add(1) == 1 {
			return 409, "removal of container " + signpostName("vip") + " is already in progress"
		}
		return 0, ""
	})
	// The removal that is in progress ends a moment later.
	var other sync.WaitGroup
	other.Add(1)
	go func() {
		defer other.Done()
		time.Sleep(150 * time.Millisecond)
		_, _ = dockerAPI("DELETE", "/containers/"+sp.ID+"?force=1", nil, nil)
	}()
	defer other.Wait()

	if err := restoreContainerParked("vip"); err != nil {
		t.Fatalf("a signpost already on its way out was reported as a failure: %v", err)
	}
	if fe.container(sp.ID) != nil {
		t.Error("the name was handed back before its signpost was gone: a container of that name cannot be created yet")
	}
}

// A removal that never ends is still said, with what Docker said of it.
func TestARemovalThatNeverEndsIsSaid(t *testing.T) {
	fe := newFakeEngine(t)
	fe.addContainer(signpostName("vip"), true, map[string]string{signpostLabel: "1", signpostNameLabel: "vip"}, nil)
	fe.refuseWith(func(method, path string) (int, string) {
		if method == "DELETE" && path == "/containers/"+signpostName("vip") {
			return 409, "removal of container " + signpostName("vip") + " is already in progress"
		}
		return 0, ""
	})
	saved := removalWait
	removalWait = 250 * time.Millisecond
	t.Cleanup(func() { removalWait = saved })

	start := time.Now()
	err := restoreContainerParked("vip")
	if err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("a signpost that is never removed: %v, want what Docker said of it", err)
	}
	if waited := time.Since(start); waited < removalWait {
		t.Errorf("gave up after %s, before the %s a removal in progress is given", waited, removalWait)
	}
}

// And one that is simply gone answers as before.
func TestASignpostAlreadyGoneIsNothingToRemove(t *testing.T) {
	newFakeEngine(t)
	if err := dockerRemoveGone(signpostName("vip")); err != nil {
		t.Errorf("a container that does not exist: %v", err)
	}
}
