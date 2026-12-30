package tun

// The name path of the datapath, measured: every DNS question the machine asks
// while a session is up goes through answerDNS, most of them for names that
// have nothing to do with the cluster. Benchmarks do not fail on a slower
// number, so the one property that must not drift silently, what a question
// already answered costs, is also held by a test below.
//
//	go test -run '^$' -bench . ./internal/tun
//
// CI runs each of them a hundred times, so they still build and still run.

import (
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// delayResolver is an agent whose answer to "resolve" takes d.
type delayResolver struct {
	d     time.Duration
	held  func(string) bool
	calls atomic.Int64
}

func (r *delayResolver) DialCluster(string) (net.Conn, error) { return nil, errors.New("none") }
func (r *delayResolver) ResolveInCluster(name string) (bool, bool) {
	r.calls.Add(1)
	time.Sleep(r.d)
	return r.held != nil && r.held(name), true
}

func aReply(q []byte) []byte {
	// header + question, then one A record 10.1.2.3
	_, p := parseName(q, 12)
	qend := p + 4
	r := append([]byte(nil), q[:qend]...)
	r[2], r[3] = 0x81, 0x80
	r[6], r[7] = 0, 1
	return append(r, 0xC0, 0x0C, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 10, 1, 2, 3)
}

var quietLog = logfn(func(string, ...any) {})

func benchUpstream(b *testing.B, reply func([]byte) []byte) *upstreamDNS {
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := c.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = c.WriteToUDP(reply(buf[:n]), from)
		}
	}()
	b.Cleanup(func() { c.Close() })
	dir := b.TempDir()
	old := graftDir
	graftDir = dir
	b.Cleanup(func() { graftDir = old })
	return newUpstream([]string{c.LocalAddr().String()})
}

func BenchmarkAnswerDNS(b *testing.B) {
	held := func(n string) bool { return n == "db" || n == "otel.monitoring.svc" }
	cases := []struct {
		name  string
		q     []byte
		relay bool
	}{
		{"bare-found-cached", query("db", 1), false},
		{"bare-absent-cached", query("ghost", 1), false},
		{"bare-aaaa", query("db", 28), false},
		{"localhost", query("localhost", 1), false},
		{"svc.namespace-held-cached", query("otel.monitoring", 1), false},
		{"dotted-public-3labels-relay", query("www.example.com", 1), true},
		{"two-labels-icann-relay", query("example.com", 1), true},
		{"two-labels-NOT-public-relay(nas.lan)", query("nas.lan", 1), true},
		{"two-labels-NOT-public-AAAA(nas.lan)", query("nas.lan", 28), true},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			res := &delayResolver{held: held}
			check := newNameChecker(func() []Dialer { return []Dialer{res} }, quietLog)
			up := benchUpstream(b, aReply)
			tab := newFaketab(fakeBase)
			if answerDNS(c.q, tab, up, check) == nil {
				b.Fatal("no answer")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				answerDNS(c.q, tab, up, check)
			}
			b.StopTimer()
			b.ReportMetric(float64(res.calls.Load())/float64(b.N), "agent-asks/op")
		})
	}
	b.Run("bare-found-cached-parallel", func(b *testing.B) {
		res := &delayResolver{held: held}
		check := newNameChecker(func() []Dialer { return []Dialer{res} }, quietLog)
		up := benchUpstream(b, aReply)
		tab := newFaketab(fakeBase)
		q := query("db", 1)
		answerDNS(q, tab, up, check)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				answerDNS(q, tab, up, check)
			}
		})
	})
}

func BenchmarkClusterShortName(b *testing.B) {
	for _, n := range []string{"db", "nas.lan", "example.com", "www.example.com", "rabbitmq.shop.svc.cluster.local"} {
		b.Run(n, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				clusterShortName(n)
			}
		})
	}
}

func BenchmarkFaketabMintExisting(b *testing.B) {
	for _, size := range []int{1, 20, 250} {
		b.Run(fmt.Sprintf("table-of-%d", size), func(b *testing.B) {
			tab := newFaketab(fakeBase)
			for i := 0; i < size; i++ {
				tab.mint(fmt.Sprintf("svc%d", i))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				tab.mint("svc0")
			}
		})
	}
}

func BenchmarkNameCheckCacheHit(b *testing.B) {
	res := &delayResolver{held: func(string) bool { return true }}
	check := newNameChecker(func() []Dialer { return []Dialer{res} }, quietLog)
	check("db")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		check("db")
	}
}

// A question already answered is the common case by far: a browser, a build
// tool and the system itself ask the same names again every few seconds. It
// must stay a lookup in a table, with no question put to the agent and next
// to nothing allocated. Measured at 4 allocations when this was written; the
// ceiling leaves room for the runtime, not for a second parse or a log line.
func TestACachedNameCostsNoQuestionAndAlmostNoMemory(t *testing.T) {
	res := &delayResolver{held: func(n string) bool { return n == "db" }}
	check := newNameChecker(func() []Dialer { return []Dialer{res} }, quietLog)
	tab := newFaketab(fakeBase)
	for _, name := range []string{"db", "ghost"} {
		q := query(name, 1)
		if answerDNS(q, tab, nil, check) == nil {
			t.Fatalf("%s: no answer", name)
		}
		before := res.calls.Load()
		allocs := testing.AllocsPerRun(200, func() { answerDNS(q, tab, nil, check) })
		if asked := res.calls.Load() - before; asked != 0 {
			t.Errorf("%s: %d question(s) put to the agent for a name answered a moment ago", name, asked)
		}
		if allocs > 8 {
			t.Errorf("%s: %.0f allocations for a cached answer, want 8 at most", name, allocs)
		}
	}
}
