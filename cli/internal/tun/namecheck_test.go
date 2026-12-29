package tun

import (
	"net"
	"sync"
	"testing"
	"time"
)

// fakeResolver is a Dialer whose agent answers the resolve verb from a map.
type fakeResolver struct {
	names map[string]bool
	ok    bool
	calls int
}

func (f *fakeResolver) DialCluster(string) (net.Conn, error) { return nil, nil }
func (f *fakeResolver) ResolveInCluster(name string) (bool, bool) {
	f.calls++
	return f.names[name], f.ok
}

// plainDialer has no ResolveInCluster at all (an exotic Dialer impl).
type plainDialer struct{}

func (plainDialer) DialCluster(string) (net.Conn, error) { return nil, nil }

func TestNameCheckerVerdictsAndCache(t *testing.T) {
	fr := &fakeResolver{names: map[string]bool{"httpbin": true}, ok: true}
	check := newNameChecker(func() []Dialer { return []Dialer{fr} }, logfn(func(string, ...any) {}))

	if !check("httpbin") {
		t.Fatal("existing name must mint")
	}
	if check("absent") {
		t.Fatal("absent name must NXDOMAIN")
	}
	// Cached: two more lookups, zero extra round-trips.
	before := fr.calls
	check("httpbin")
	check("absent")
	if fr.calls != before {
		t.Fatalf("cache miss: %d extra agent calls", fr.calls-before)
	}
}

func TestNameCheckerFallsBackToMinting(t *testing.T) {
	log := logfn(func(string, ...any) {})
	// Old agent (ok=false): mint as before.
	old := &fakeResolver{names: map[string]bool{}, ok: false}
	if !newNameChecker(func() []Dialer { return []Dialer{old} }, log)("whatever") {
		t.Fatal("an old agent must fall back to minting")
	}
	// No transports at all: mint.
	if !newNameChecker(func() []Dialer { return nil }, log)("whatever") {
		t.Fatal("no transports must fall back to minting")
	}
	// A Dialer without the facet: mint.
	if !newNameChecker(func() []Dialer { return []Dialer{plainDialer{}} }, log)("whatever") {
		t.Fatal("a facet-less dialer must fall back to minting")
	}
}

func TestNameCheckerAnyClusterWins(t *testing.T) {
	a := &fakeResolver{names: map[string]bool{}, ok: true}
	b := &fakeResolver{names: map[string]bool{"svc": true}, ok: true}
	check := newNameChecker(func() []Dialer { return []Dialer{a, b} }, logfn(func(string, ...any) {}))
	if !check("svc") {
		t.Fatal("a name present in ANY connected cluster must mint")
	}
}

// slowResolver answers after a delay, and counts how many times it was asked.
type slowResolver struct {
	delay time.Duration
	mu    sync.Mutex
	calls int
}

func (s *slowResolver) DialCluster(string) (net.Conn, error) { return nil, nil }
func (s *slowResolver) ResolveInCluster(string) (bool, bool) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	time.Sleep(s.delay)
	return false, true // answered: the name is absent
}
func (s *slowResolver) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls }

// The Windows shape, and the reason this cost a CI leg: one name is asked about
// SEVERAL TIMES AT ONCE. The search suffix turns `svc` into a query for
// `svc.plug` and one for `svc` - both land on this key - and the resolver
// re-sends after about a second while nothing has answered yet.
//
// The cache cannot help there: it only holds an answer once one is back. So
// each question used to open its own session and wait out the agent's budget,
// which an ABSENT name burns in full by definition - the agent cannot say "no"
// before it has finished looking. Stacked up, they outlasted what a client
// waits: a leg gave up resolving after 8s on a name plug decides in under two.
func TestConcurrentQuestionsAboutOneNameCostOneRoundTrip(t *testing.T) {
	slow := &slowResolver{delay: 200 * time.Millisecond}
	check := newNameChecker(func() []Dialer { return []Dialer{slow} }, logfn(func(string, ...any) {}))

	const askers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	minted := make([]bool, askers)
	for i := 0; i < askers; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); <-start; minted[i] = check("absent") }(i)
	}
	began := time.Now()
	close(start)
	wg.Wait()
	took := time.Since(began)

	if n := slow.count(); n != 1 {
		t.Fatalf("one name asked %d times at once cost %d agent round trips - want 1", askers, n)
	}
	// Serialised, eight of these would take 1.6s. The bound is deliberately
	// loose: what is asserted is that they did not queue, not a stopwatch.
	if took > time.Second {
		t.Fatalf("the questions queued: %s for %d concurrent lookups of one name", took.Round(time.Millisecond), askers)
	}
	for i, m := range minted {
		if m {
			t.Fatalf("asker %d minted a name the agent said was absent - a waiter got the wrong verdict", i)
		}
	}
}

func TestAnswerDNSHonestNXDOMAIN(t *testing.T) {
	tab := newFaketab(fakeBase)
	deny := nameChecker(func(string) bool { return false })
	resp := answerDNS(query("ghost", 1), tab, newUpstream(nil), deny)
	if resp == nil {
		t.Fatal("no response")
	}
	if rcode := resp[3] & 0x0F; rcode != 3 {
		t.Fatalf("want NXDOMAIN (3), got rcode %d", rcode)
	}
	if _, ok := tab.lookup(fakeBase | 1); ok {
		t.Fatal("a denied name must not be minted")
	}
}

// The poisoning this guards against, reproduced live on a real cluster: a
// session is killed, its name is gone from the cluster, and the stub kept
// answering "found" from a FIVE-MINUTE cache - minting a fake address that, on
// a plugged workstation running Docker Desktop, was echoed back INTO the
// cluster (the embedded DNS forwards absent names upstream, which is us). A
// gateway inside the cluster then cached an address that only exists on this
// machine, and stayed broken until restarted.
//
// The product property is: plug's answers are honest within checkTTL, in BOTH
// directions. This test pays real seconds for it on purpose - it is the direct
// regression test for the incident, against the shipped constant.
func TestAVerdictNeverOutlivesCheckTTL(t *testing.T) {
	if testing.Short() {
		t.Skip("sleeps past checkTTL")
	}
	fr := &fakeResolver{names: map[string]bool{"orders-svc": true}, ok: true}
	check := newNameChecker(func() []Dialer { return []Dialer{fr} }, logfn(func(string, ...any) {}))

	if !check("orders-svc") {
		t.Fatal("served name must mint")
	}
	// The Ctrl-C: the name vanishes from the cluster.
	fr.names["orders-svc"] = false

	time.Sleep(checkTTL + 500*time.Millisecond)
	if check("orders-svc") {
		t.Fatal("the stub still said a killed session's name existed after checkTTL - this is the gateway-poisoning bug")
	}

	// And the other direction: an absent name that gets SERVED must appear
	// within the same bound, not linger as NXDOMAIN.
	if check("brand-new") {
		t.Fatal("absent name must NXDOMAIN")
	}
	fr.names["brand-new"] = true
	time.Sleep(checkTTL + 500*time.Millisecond)
	if !check("brand-new") {
		t.Fatal("a freshly served name stayed NXDOMAIN past checkTTL")
	}
}

// muteResolver is an attached cluster that answers, then stops answering: a
// tunnel that reconnects, a connection gone silent.
type muteResolver struct {
	names map[string]bool
	mute  bool
}

func (m *muteResolver) DialCluster(string) (net.Conn, error) { return nil, nil }
func (m *muteResolver) ResolveInCluster(name string) (bool, bool) {
	if m.mute {
		return false, false
	}
	return m.names[name], true
}

// A cluster that cannot answer vouches for nothing. It used to answer "found"
// for every name while its tunnel was down, and a dotted name is minted on a
// cluster's yes alone: jira.corp, nas.lan, every name of the local network
// asked meanwhile got an address of plug's fake range, for the whole machine.
// A bare name is still minted, as plug always did. Would have caught:
// ResolveInCluster returning (true, true) on a tunnel that never answered.
func TestAMuteClusterVouchesForNothing(t *testing.T) {
	m := &muteResolver{mute: true}
	now := time.Unix(1000, 0)
	c := newNameCache(func() []Dialer { return []Dialer{m} }, logfn(func(string, ...any) {}))
	c.now = func() time.Time { return now }

	if c.check("jira.corp") {
		t.Fatal("a dotted name nobody vouched for was minted: it may be a name of the local network")
	}
	if !c.check("web") {
		t.Fatal("a bare name must be minted when nobody can answer, as before")
	}
}

// A name the cluster vouched for a moment ago stays the cluster's while the
// tunnel reconnects: the process using it must not get NXDOMAIN at every blip.
// Bounded (staleYes), ended at once by a cluster that answers no, and never
// applied once no cluster is attached: a session that is over must not leave
// its names minted, which is the poisoning checkTTL was shortened against.
func TestAConfirmedNameSurvivesABlipAndNothingElse(t *testing.T) {
	m := &muteResolver{names: map[string]bool{"db.orders": true}}
	attached := []Dialer{m}
	now := time.Unix(1000, 0)
	c := newNameCache(func() []Dialer { return attached }, logfn(func(string, ...any) {}))
	c.now = func() time.Time { return now }

	if !c.check("db.orders") {
		t.Fatal("the cluster said yes")
	}
	// The tunnel goes mute, and the verdict expires.
	m.mute = true
	now = now.Add(checkTTL + time.Second)
	if !c.check("db.orders") {
		t.Fatal("a name confirmed a moment ago became NXDOMAIN at the first blip")
	}
	if c.check("nas.lan") {
		t.Fatal("a name never confirmed was minted during the blip")
	}
	// Past the bound it is nobody's again.
	now = now.Add(staleYes + checkTTL)
	if c.check("db.orders") {
		t.Fatal("a yes outlived staleYes with no cluster to confirm it")
	}

	// A cluster that answers no ends it at once.
	m.mute = false
	if !c.check("db.orders") {
		t.Fatal("the cluster answers again and says yes")
	}
	m.names["db.orders"] = false
	now = now.Add(checkTTL + time.Second)
	if c.check("db.orders") {
		t.Fatal("the cluster said no and the name was still minted")
	}

	// And with the session over, nothing is kept: no cluster, no stale yes.
	m.names["db.orders"] = true
	now = now.Add(checkTTL + time.Second)
	if !c.check("db.orders") {
		t.Fatal("the cluster said yes")
	}
	attached = nil
	now = now.Add(checkTTL + time.Second)
	if c.check("db.orders") {
		t.Fatal("a name stayed minted after its cluster was detached: this is the gateway-poisoning bug")
	}
}
