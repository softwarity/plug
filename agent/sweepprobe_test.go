package agent

import (
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// A session that is gone with its address answers nothing, and asking it waits
// out a dial. A pass asks them all at once and then acts in the listing's
// order, so sixteen of them cost one wait and not sixteen.
func TestThePassAsksEverySessionAtOnceAndActsInOrder(t *testing.T) {
	const n, wait = 16, 200 * time.Millisecond
	var asked atomic.Int32
	var dropped []int // by the pass alone, one object after the other
	items := make([]sweepItem, 0, n+1)
	for i := range n {
		items = append(items, sweepItem{
			key:  strconv.Itoa(i),
			live: func() bool { asked.Add(1); time.Sleep(wait); return i%4 == 0 },
			drop: func() { dropped = append(dropped, i) },
		})
	}
	// Within its grace: judged by its stamp, and its session is not asked.
	items = append(items, sweepItem{stamp: lingerStamp(), live: func() bool {
		t.Error("the session of a lingering object was asked")
		return false
	}, drop: func() { t.Error("a lingering object within its grace was dropped") }})

	began := time.Now()
	sweep(func() []sweepItem { return items })
	if took := time.Since(began); took > n*wait/2 {
		t.Errorf("the pass took %s for %d sessions that each wait %s: asked one after the other", took, n, wait)
	}
	if got := asked.Load(); got != n {
		t.Errorf("%d sessions asked, want %d", got, n)
	}
	want := []int{1, 2, 3, 5, 6, 7, 9, 10, 11, 13, 14, 15}
	if !reflect.DeepEqual(dropped, want) {
		t.Errorf("dropped %v, want the objects whose session is gone, in the listing's order: %v", dropped, want)
	}
}

// The pass runs under a guard that keeps one bad object from ending the agent.
// A question asked aside must fail where that guard is.
func TestASessionQuestionThatPanicsDoesSoInThePass(t *testing.T) {
	defer func() {
		if r := recover(); r != "a receipt nobody can read" {
			t.Fatalf("recovered %v in the pass, want the question's own panic", r)
		}
	}()
	sweep(func() []sweepItem {
		return []sweepItem{
			{live: func() bool { return true }},
			{live: func() bool { panic("a receipt nobody can read") }},
		}
	})
	t.Fatal("the pass went on past a question that panicked")
}
