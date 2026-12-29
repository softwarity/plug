package tun

import (
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// buildStack wires a userspace TCP/IP stack onto a channel endpoint. The NIC is
// promiscuous + spoofing with a catch-all v4 route, so the stack accepts SYNs to
// ANY fake destination and may reply from it. Every accepted TCP flow is handed
// to handleTCP, which splices it to the SSH tunnel by name; DNS (UDP:53 to the
// instance's dnsIP) is answered in-stack by handleDNS.
// flow is an intercepted connection as the machine's socket table knows it:
// the app's source port and the destination it dialled, a fake address and the
// service's port. It takes both to name one socket. A port alone is also a
// listener's, or another connection's to somewhere else, and the first of those
// the table lists would answer for the flow.
type flow struct {
	srcPort uint16
	dst     netip.AddrPort
}

// dialFunc picks the cluster transport for an intercepted flow, returning the
// transport and the cluster key it was attributed to (for logs), or ok=false to
// refuse it (unattributable → RST). Single-cluster returns a constant
// (constDial); multicluster resolves flow→PID→cluster→tunnel.
type dialFunc func(f flow, name string) (d Dialer, cluster string, ok bool)

// constDial is the single-cluster case: every flow goes to the one transport, no
// attribution. This keeps the proven single-cluster datapath behaviour exact.
func constDial(tr Dialer) dialFunc {
	return func(flow, string) (Dialer, string, bool) { return tr, "", true }
}

// refusedLimiter throttles the "unattributable flow" log. While a cluster is
// active the TUN also catches the machine's own bare-name probes (Windows WPAD,
// mDNS…) that can't be attributed to any cluster - dozens of lines a second that
// otherwise drown the real datapath log. First sight of a name logs; repeats are
// dropped for the window.
var refusedLimiter = newLogLimiter(30 * time.Second)

// connLimiter throttles the per-connection "→ target (by name)" line: the FIRST
// flow to a target is worth seeing (proof the datapath works for that name), but
// a chatty app opens hundreds - they drowned the child's own console output.
var connLimiter = newLogLimiter(10 * time.Minute)

// dialErrLimiter throttles per-target dial failures: a service that is down
// while an app retries in a loop used to write one line per attempt (a real
// 300MB daemon.log). First failure logs; repeats stay quiet for the window.
var dialErrLimiter = newLogLimiter(30 * time.Second)

// udpDropLimiter throttles the "udp dropped" line: plug carries TCP only (SSH
// direct-tcpip is stream-only), so a named UDP flow goes nowhere - but the old
// silent drop left the app hanging with no diagnostic at all. First sight of a
// target names the drop; a chatty client stays quiet for the window.
var udpDropLimiter = newLogLimiter(30 * time.Second)

type logLimiter struct {
	mu     sync.Mutex
	last   map[string]time.Time
	window time.Duration
	now    func() time.Time // time.Now, replaceable by a test
}

// limiterMax bounds the keys a limiter remembers. The keys are names and
// targets, fed by every process on the machine (a Docker Desktop VM forwarding
// its containers' lookups here, a browser's prefetches), and a daemon that runs
// for weeks used to keep every one of them for ever. At the bound, entries
// whose window has passed are forgotten; they would answer "allow" anyway.
const limiterMax = 4096

func newLogLimiter(window time.Duration) *logLimiter {
	return &logLimiter{last: map[string]time.Time{}, window: window, now: time.Now}
}

// allow reports whether key may be logged now, recording the time when it may.
func (l *logLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if t, ok := l.last[key]; ok && now.Sub(t) < l.window {
		return false
	}
	if len(l.last) >= limiterMax {
		l.purge(now)
	}
	l.last[key] = now
	return true
}

// purge forgets every key whose window has passed and, if that was not enough
// (a burst of fresh keys), everything: a repeat that is logged once more is
// cheaper than a map that only grows.
func (l *logLimiter) purge(now time.Time) {
	for k, t := range l.last {
		if now.Sub(t) >= l.window {
			delete(l.last, k)
		}
	}
	if len(l.last) >= limiterMax {
		l.last = map[string]time.Time{}
	}
}

func buildStack(tab *faketab, df dialFunc, upstream *upstreamDNS, check nameChecker, log logfn) (*stack.Stack, *channel.Endpoint) {
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	// The queue toward the TUN device. Full, the endpoint drops the packet and
	// says nothing: at 512 a bulk flow lost a fraction of a percent of its
	// segments to this alone (measured against a 4 MiB window), each loss a
	// retransmission and a halved window. 4096 packets is six megabytes at
	// the very most and was never seen to fill.
	ep := channel.New(4096, mtu, "")
	s.CreateNIC(nicID, ep)
	s.SetPromiscuousMode(nicID, true)
	s.SetSpoofing(nicID, true)
	// All fakes are IPv4 (the resolver hands out 198.18/15 and NODATAs AAAA), so a
	// single v4 catch-all route suffices; stray v6 packets are simply dropped.
	s.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: nicID})

	tcpFwd := tcp.NewForwarder(s, 0, 2048, func(r *tcp.ForwarderRequest) {
		handleTCP(r, tab, df, log)
	})
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpFwd.HandlePacket)

	// DNS lives INSIDE the stack: the child (and, on macOS, the whole system
	// resolver we repoint) sends queries to dnsIP:53; they arrive as IP packets
	// and this UDP forwarder answers them. No loopback socket - so getaddrinfo on
	// macOS, which ignores /etc/resolv.conf, reaches us via the system resolver.
	// The handler answers with "handled", which is what the forwarder's own
	// HandlePacket returns to the stack. gvisor grew that return value; before it,
	// HandlePacket answered true unconditionally, so true is what keeps the
	// behaviour identical. It is also correct here on its own terms: every UDP
	// packet reaching this address is a query for us, and telling the stack
	// otherwise would have it answer port-unreachable to the resolver we just
	// pointed at ourselves.
	udpFwd := udp.NewForwarder(s, func(r *udp.ForwarderRequest) bool {
		handleDNS(r, tab, upstream, check, log)
		return true
	})
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpFwd.HandlePacket)
	return s, ep
}

// handleTCP completes the netstack handshake for one intercepted flow, maps its
// fake destination back to the cluster name, dials the tunnel, and relays.
func handleTCP(r *tcp.ForwarderRequest, tab *faketab, df dialFunc, log logfn) {
	id := r.ID()
	fake := addrToU32(id.Local.Addr()) // Local = the original destination
	name, ok := tab.lookup(fake)
	if !ok {
		r.Complete(true) // RST - we never minted this fake
		return
	}
	// Pick the cluster this flow belongs to. Remote's port is the app's source
	// port and Local what it dialled, the socket the multicluster router looks up (flow→PID→ancestry→cluster). We refuse an unattributable
	// flow rather than mis-route it. Single-cluster (constDial) always
	// attributes, so this path is unchanged there.
	var dst [4]byte
	binary.BigEndian.PutUint32(dst[:], fake)
	dialer, cluster, ok := df(flow{srcPort: id.Remote.Port(), dst: netip.AddrPortFrom(netip.AddrFrom4(dst), id.Local.Port())}, name)
	if !ok {
		if refusedLimiter.allow(name) {
			log.f("tun: → %s: refused (unattributable flow; repeats hidden)", name)
		}
		r.Complete(true) // RST - flow can't be attributed to a cluster
		return
	}
	via := ""
	if cluster != "" {
		via = " via " + cluster
	}
	target := net.JoinHostPort(name, strconv.Itoa(int(id.Local.Port())))

	// Dial the cluster BEFORE accepting the client's connection, off the forwarder
	// goroutine. A failed dial then RSTs at once (Complete(true)) instead of
	// half-opening a connection the client keeps retransmitting into - which
	// spammed the log and raced the SSH channel. It also makes reachability honest:
	// the client sees ESTABLISHED only once the flow is spliced end to end, so a
	// name that isn't in this cluster is cleanly refused.
	go func() {
		up, err := dialer.DialCluster(target)
		if err != nil {
			if dialErrLimiter.allow(target) {
				log.f("tun: %s%s: %v (repeats hidden 30s)", target, via, err)
			}
			r.Complete(true) // RST - unreachable in that cluster
			return
		}
		var wq waiter.Queue
		ep, terr := r.CreateEndpoint(&wq)
		if terr != nil {
			up.Close()
			r.Complete(true)
			return
		}
		r.Complete(false) // accept - established end to end
		// Per cluster as well as per name: a name two clusters hold is two
		// routes, and a flow that went to the other one must show in the log.
		if connLimiter.allow(target + via) {
			log.f("tun: %s:%d → %s%s (by name; more flows to it stay quiet)", ipStr(fake), id.Local.Port(), target, via)
		}
		relay(gonet.NewTCPConn(&wq, ep), up)
	}()
}

// handleDNS answers one DNS query that arrived at this instance's dnsIP:53
// through the TUN. gVisor's UDP forwarder binds the endpoint to the packet's
// destination (dnsIP), connects it to the source, and re-injects the query - so
// Read yields the question and Write replies to the client. Any UDP flow that is
// NOT our resolver is drained and dropped (CreateEndpoint+Close, so the cloned
// packet is released) - LOUDLY when it targeted a minted name: plug serves only
// DNS in-stack, and the app deserves to know why nothing answers.
func handleDNS(r *udp.ForwarderRequest, tab *faketab, upstream *upstreamDNS, check nameChecker, log logfn) {
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		return
	}
	id := r.ID()
	if fake := addrToU32(id.Local.Addr()); fake != tab.dnsIP() || id.Local.Port() != 53 {
		if name, ok := tab.lookup(fake); ok && udpDropLimiter.allow(name) {
			log.f("tun: udp %s:%d dropped - plug tunnels TCP only (repeats hidden 30s)", name, id.Local.Port())
		}
		ep.Close()
		return
	}
	conn := gonet.NewUDPConn(&wq, ep)
	go func() {
		defer conn.Close()
		// 1232, not 512: a query carrying an EDNS0 OPT record announcing that size
		// is itself allowed to be that long, and a short read would truncate the
		// question before it was ever parsed.
		buf := make([]byte, maxRelayReply)
		// A resolver (glibc getaddrinfo) sends A and AAAA from the SAME socket, so
		// both land on THIS endpoint. Read in a loop and answer each - reading only
		// once loses the second query, and the client then stalls until its retry
		// timeout (which e.g. blows pymongo's 5s serverSelectionTimeout).
		for {
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, err := conn.Read(buf)
			if err != nil {
				return // idle past the deadline (or closed) → done with this client
			}
			if resp := answerDNS(buf[:n], tab, upstream, check); resp != nil {
				_, _ = conn.Write(resp)
				if dnsTrace {
					traceDNS(buf[:n], resp, log)
				}
			}
		}
	}()
}

// closeWriter is the half-close capability shared by gonet.TCPConn, *net.TCPConn
// and the SSH channel conn - used to propagate EOF in one direction.
type closeWriter interface{ CloseWrite() error }

// relay splices two connections, half-closing each side on EOF and tearing both
// down once both directions finish.
//
// One of TWO copies of this function; the other is agent/main.go's relay, and
// the agent is a separate module, so a shared one would mean publishing a
// package for fifteen lines. Kept duplicated on purpose, and kept identical in
// behaviour. (A third copy used to live in cli/internal/tunnel/transport.go; what
// is there now is Exposed.relayLocal in expose.go, which is a different thing:
// it dials the local side itself and replays sniffed bytes first.)
//
// The else branch below is the part that once differed. Without it, a direction
// that finished copying into a conn with no CloseWrite signalled nothing, so the
// other direction could wait on an EOF that never came and this function never
// returned. It does not bite today - both ends here (gonet.TCPConn, ssh.Channel)
// implement CloseWrite - which is exactly why it survived the copies.
func relay(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if cw, ok := dst.(closeWriter); ok {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
	a.Close()
	b.Close()
}

// addrToU32 packs a gVisor IPv4 address into the fake-table key space.
func addrToU32(a tcpip.Address) uint32 {
	if !a.Is4() {
		return 0
	}
	b := a.As4()
	return binary.BigEndian.Uint32(b[:])
}

// dnsTrace logs every answer this resolver gives, unthrottled, when
// PLUG_DNS_TRACE=1 is in the datapath's environment. The ordinary log keeps one
// NXDOMAIN line per name per thirty seconds, which is right for a working day
// and blind for a diagnosis: whether a name the system says it cannot resolve
// was asked here at all, and what it was told, is the one question it cannot
// answer.
var dnsTrace = os.Getenv("PLUG_DNS_TRACE") == "1"

// traceDNS writes one line for a question and its answer: name, type, rcode
// and how many answers it carried.
func traceDNS(q, resp []byte, log logfn) {
	if len(q) < 13 || len(resp) < 8 {
		return
	}
	name, p := parseName(q, 12)
	qtype := 0
	if p+2 <= len(q) {
		qtype = int(binary.BigEndian.Uint16(q[p:]))
	}
	log.f("tun: dns-trace %s type=%d rcode=%d answers=%d", name, qtype, resp[3]&0x0f, binary.BigEndian.Uint16(resp[6:8]))
}
