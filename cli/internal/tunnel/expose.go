package tunnel

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// The reverse direction: the agent's sshd listens on an ALLOCATED port (a
// standard remote forward on 0.0.0.0:0 - sshd picks a free one and reports
// it), the signpost the agent provisions for the session carries the DNS name
// and relays <Name>:<ClusterPort> to that port, and every connection is relayed
// down this session's SSH connection to 127.0.0.1:<LocalPort>. The listener
// lives and dies with the session: Ctrl-C and the port closes, nothing to
// clean up cluster-side.
//
// The agent-side port is ALLOCATED, never the cluster port itself, because the
// cluster port is not unique on the agent: inside the cluster every service
// has its own IP, so orders-svc:3000 and mail-svc:3000 coexist naturally, but
// through plug all the names converge on ONE agent container, where a fixed
// :3000 could bind only once and the second session bounced with "tcpip-forward
// request denied". The port is plumbing between the signpost and this session;
// nothing outside ever sees it.

// ExposeSpec is one -s mapping: <Name>:<ClusterPort>:<LocalPort>.
type ExposeSpec struct {
	Name        string // cluster DNS name - used for messages and the path check
	ClusterPort string
	LocalPort   string
	// PortVar is set when the third field named the port instead of pinning it
	// (-s web:8080:PORT): plug picks a free local port, fills LocalPort in, and
	// substitutes {PortVar} in the child's command line. Carried on the spec
	// because it IS the third field's other spelling; nothing in this package
	// reads it - by the time a spec is armed, LocalPort is resolved.
	PortVar string
}

func (s ExposeSpec) String() string {
	return s.Name + ":" + s.ClusterPort + " -> localhost:" + s.LocalPort
}

// exposeRearmEvery paces re-bind attempts after a reconnect: the agent's sshd
// may hold the dead connection's bind until its keepalive gives up on it
// (ClientAliveInterval×CountMax server-side, ~90s worst case). A var, not a
// const, so a test can drive hundreds of re-arm rounds without spending five
// seconds apiece (same trick as exposeVerifyBudget in the caller).
var exposeRearmEvery = 5 * time.Second

// exposeTransport is the slice of *Transport an armed mapping uses: an
// interface, not the concrete type, so the accept / re-arm / verify loops can
// be driven without a live sshd (same reason as pinger in transport.go). The
// whole reverse data path was untestable, and therefore untested, while this
// was a *Transport.
type exposeTransport interface {
	reconnectFrom(stale *ssh.Client) (*ssh.Client, error)
	DialClusterTimeout(addr string, d time.Duration) (net.Conn, error)
	note(format string, a ...any)
}

// Exposed is one armed mapping. Verify checks the full path once; the
// background goroutine keeps the mapping armed across transport reconnects.
type Exposed struct {
	t    exposeTransport
	spec ExposeSpec

	// Self-test state: while `nonce` is non-nil, each accepted connection is
	// sniffed for the nonce before being relayed; Verify disarms it afterwards
	// so steady-state accepts pay zero overhead.
	nonce atomic.Pointer[[]byte]
	hit   chan struct{}

	// mu guards the two fields below. Both are genuinely shared: a name exposed
	// on several ports has one Exposed per port, all re-arming at once when the
	// transport dies, while the re-provisioning reads EVERY member's agentPort
	// to rebuild the signpost. And rearmHook is set after Expose returns -
	// after network round-trips - so a reconnect can land on it mid-write.
	mu sync.Mutex

	// agentPort is the sshd-allocated port the current forward listens on.
	agentPort string

	// ln is the listener the forward rides now, and closed says the mapping
	// was let go of (Close): serve then ends instead of re-arming it.
	ln     net.Listener
	closed bool

	// rearmHook re-provisions a DYNAMIC name after a reconnect: rearm re-binds
	// only the sshd forward - on a NEW allocated port - but a restarted agent
	// GC's the signpost, so the name must be re-created (and re-verified)
	// pointing at that port. It only SIGNALS: one re-provisioner per name
	// coalesces the whole wave (see socks_run.go), because a name's members
	// re-arm independently and rebuilding the signpost once per member would
	// both read half-stale ports and pay the rebuild N times.
	rearmHook func()
}

// OnRearm registers a hook signalled after every reconnect re-binds the
// forward - used to re-provision a dynamic name a restarted agent may have
// swept. Safe to call at any time: a reconnect racing this write sees either
// no hook (nothing to re-provision yet - the name is not even created) or the
// complete one.
//
// The hook MUST NOT BLOCK. It is called from the accept loop, which has to stay
// live to catch the nonce that Verify sends back through the cluster: a hook that
// waits on anything stalls that loop and times out the very verification it
// triggered. The only hook there has ever been is a non-blocking channel send.
// Anything heavier belongs in a goroutine the hook starts itself.
func (e *Exposed) OnRearm(hook func()) {
	e.mu.Lock()
	e.rearmHook = hook
	e.mu.Unlock()
}

// Expose arms spec on the transport: it binds 0.0.0.0:<ClusterPort> agent-side
// and relays every connection to 127.0.0.1:<LocalPort>. The first bind failure
// is returned synchronously (a taken port - another session? - must fail loud);
// after a transport reconnect the mapping re-arms itself in the background.
func (t *Transport) Expose(spec ExposeSpec) (*Exposed, error) {
	cl := t.current()
	if cl == nil {
		var err error
		if cl, err = t.reconnectFrom(nil); err != nil {
			return nil, err
		}
	}
	ln, port, err := listenRemote(cl, spec)
	if err != nil {
		return nil, err
	}
	e := &Exposed{t: t, spec: spec, agentPort: port, ln: ln, hit: make(chan struct{}, 1)}
	go e.serve(ln, cl)
	return e, nil
}

// closeWait bounds how long Close waits for the agent to acknowledge: on a
// connection that died unnoticed the request would otherwise hold a teardown
// until the keepalive gives up on it.
var closeWait = 2 * time.Second

// Close lets go of the mapping: the agent stops listening for it, and it is
// not re-armed after a reconnect. The transport it rides stays open, which is
// the point. A forward armed only to ask a question (a session's liveness
// port, when the workload turned out to mount nothing) could only be released
// by closing its transport, so it was given a connection of its own to close.
func (e *Exposed) Close() {
	e.mu.Lock()
	ln := e.ln
	e.closed, e.ln = true, nil
	e.mu.Unlock()
	if ln == nil {
		return
	}
	done := make(chan struct{})
	go func() { _ = ln.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(closeWait):
	}
}

func (e *Exposed) isClosed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

// Spec is the mapping this Exposed arms - the grouping key for the one
// serve-name per NAME that a multi-port name needs.
func (e *Exposed) Spec() ExposeSpec { return e.spec }

// AgentPort is the sshd-allocated port this session's forward listens on -
// what the signpost must relay to. A reconnect re-allocates it, so read it
// when building the verb, never cache it.
func (e *Exposed) AgentPort() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.agentPort
}

// remoteBinder is the slice of *ssh.Client listenRemote needs: an interface so
// the "sshd allocated no usable port" degradation can be checked without an
// sshd too old to have one.
type remoteBinder interface {
	Listen(n, addr string) (net.Listener, error)
}

// listenRemote asks sshd for an allocated port and hands back the listener
// riding it. A var, like guardStorePath in the parent package, so a test can
// put a listener it controls under serve/rearm.
var listenRemote = func(cl remoteBinder, spec ExposeSpec) (net.Listener, string, error) {
	ln, err := cl.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return nil, "", fmt.Errorf("agent refused to open a forward for %s:%s: %w",
			spec.Name, spec.ClusterPort, err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil || port == "0" {
		ln.Close()
		// Two different failures, and they used to share one message with a %v of
		// an error that is nil in the second case: the reader was told the address
		// was unparsable and then shown "<nil>" as the reason.
		if err != nil {
			return nil, "", fmt.Errorf("agent opened a forward for %s:%s but its address is unreadable: %w",
				spec.Name, spec.ClusterPort, err)
		}
		return nil, "", fmt.Errorf("agent allocated no usable port for %s:%s: it answered port 0, "+
			"which means its sshd does not implement dynamic allocation",
			spec.Name, spec.ClusterPort)
	}
	return ln, port, nil
}

// serve accepts until the SSH connection under ln dies, then re-arms the
// mapping on a healthy connection and keeps going - the same self-heal
// contract as the forward direction. Only a Close()d transport (the session
// ending) stops it.
func (e *Exposed) serve(ln net.Listener, cl *ssh.Client) {
	for {
		for {
			conn, err := ln.Accept()
			if err != nil {
				break // the connection under this listener is gone (or transport Close())
			}
			go e.handle(conn)
		}
		if e.isClosed() {
			return // let go of on purpose: nothing to re-arm
		}
		var err error
		if ln, cl, err = e.rearm(cl); err != nil {
			return
		}
		// The sshd forward is re-bound ON A NEW ALLOCATED PORT; and if the agent
		// restarted it GC'd the dynamic signpost too. Either way the signpost
		// must be re-provisioned to relay to the new port, and re-verified.
		//
		// Called INLINE, and this comment used to claim the opposite: that it ran
		// in the background so the Accept loop stayed live for Verify's nonce. The
		// requirement is real, the background was not. It works because the only
		// hook there has ever been is a non-blocking send, so the accept loop is
		// never held. That requirement now lives on OnRearm, where whoever writes
		// the next hook will read it, rather than in a comment here describing a
		// goroutine that does not exist.
		e.mu.Lock()
		hook := e.rearmHook
		e.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
}

// rearm re-establishes the remote listener after the connection under it died.
// dead is the only client ever handed to reconnectFrom, so a live shared
// connection is never torn down (reconnectFrom returns the current client
// untouched once someone - us or the keepalive - has replaced dead). The bind
// retry never gives up while the session lives: after a rough disconnect the
// agent's sshd can hold the dead bind for ~90s, and a port taken by another
// session may free up hours later. Only a Close()d transport ends the loop.
func (e *Exposed) rearm(dead *ssh.Client) (net.Listener, *ssh.Client, error) {
	for attempt := 0; ; attempt++ {
		if e.isClosed() {
			// Let go of while its bind kept failing: nobody holds the mapping,
			// and the connection it rides belongs to somebody else.
			return nil, nil, errClosed
		}
		cl, err := e.t.reconnectFrom(dead)
		if err == nil {
			ln, port, lerr := listenRemote(cl, e.spec)
			if lerr == nil {
				e.mu.Lock()
				if e.closed {
					// Closed while this bind was in flight: it is not wanted.
					e.mu.Unlock()
					_ = ln.Close()
					return nil, nil, errClosed
				}
				e.agentPort = port
				e.ln = ln
				e.mu.Unlock()
				e.t.note("expose %s re-armed", e.spec)
				return ln, cl, nil
			}
			// Bind still held server-side, or this client died meanwhile (then
			// the transport keepalive will swap in a fresh one for the next
			// round). Either way: wait and retry.
			err = lerr
		} else if errors.Is(err, errClosed) {
			return nil, nil, err // session ending
		} else if ce := (*ClosedError)(nil); errors.As(err, &ce) {
			return nil, nil, err // ended by the agent: never coming back
		}
		// else: transient dial failure (network still down) - keep trying.
		if attempt%12 == 0 { // one note a minute, not one every 5s
			e.t.note("expose %s: re-arming… (%v)", e.spec, err)
		}
		time.Sleep(exposeRearmEvery)
	}
}

// handle relays one accepted connection. While the self-test nonce is armed
// (the short Verify window at startup), the first bytes are sniffed so Verify
// can tell "the full path loops back to THIS session" from "something else
// answered". SSH channel conns have no read deadlines (SetReadDeadline is a
// no-op error in x/crypto), so the sniff is bounded by racing the read against
// a timer: a flow that hasn't spoken within the grace is spliced to the local
// service with its pending read re-attached - a server-first protocol sees the
// local greeting immediately and loses nothing.
func (e *Exposed) handle(conn net.Conn) {
	np := e.nonce.Load()
	if np == nil {
		e.relayLocal(conn, nil, nil)
		return
	}
	buf := make([]byte, len(*np))
	nc := make(chan int, 1)
	go func() { n, _ := io.ReadFull(conn, buf); nc <- n }()
	select {
	case n := <-nc:
		if n == len(*np) && bytes.Equal(buf, *np) {
			select {
			case e.hit <- struct{}{}:
			default:
			}
			conn.Close()
			return
		}
		e.relayLocal(conn, buf[:n], nil)
	case <-time.After(500 * time.Millisecond):
		e.relayLocal(conn, buf, nc)
	}
}

// relayLocal dials the local service and splices conn to it, with the same
// half-close semantics as relay(). sniffed bytes already consumed from conn
// are written to the local side first; if pending is non-nil the sniff read is
// still in flight - the client→local direction waits for it while local→client
// flows immediately.
func (e *Exposed) relayLocal(conn net.Conn, sniffed []byte, pending <-chan int) {
	local, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", e.spec.LocalPort), 5*time.Second)
	if err != nil {
		// The local service isn't up (yet) - refuse this flow, exactly like a
		// container whose process hasn't bound its port. Closing conn also
		// unblocks a pending sniff read.
		conn.Close()
		return
	}
	closeWrite := func(c net.Conn) {
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		} else {
			c.Close()
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // client → local (delivers the sniffed prefix first)
		defer wg.Done()
		prefix := sniffed
		if pending != nil {
			prefix = sniffed[:<-pending]
		}
		if len(prefix) > 0 {
			if _, err := local.Write(prefix); err != nil {
				conn.Close()
				local.Close()
				return
			}
		}
		io.Copy(local, conn)
		closeWrite(local)
	}()
	go func() { // local → client
		defer wg.Done()
		io.Copy(conn, local)
		closeWrite(conn)
	}()
	wg.Wait()
	conn.Close()
	local.Close()
}

// Verify proves the full loop once: it dials <Name>:<ClusterPort> through the
// agent - resolving the name exactly as any cluster workload would - writes a
// nonce, and checks the nonce lands back on THIS session's listener.
//
// d bounds the cluster-side DIAL only, so a caller that will retry can probe a
// still-provisioning name for a short budget instead of the full one (see
// DialClusterTimeout). Once the channel is open the path exists, so a nonce that
// doesn't come back is a verdict, not a race - something else is answering the
// name - and it keeps the full window to be reached.
func (e *Exposed) Verify(d time.Duration) error {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil // can't verify, don't block the session on it
	}
	// Drain a late hit from a PRIOR attempt: its buffered token would otherwise
	// satisfy this attempt's select without our nonce ever arriving (false pass).
	select {
	case <-e.hit:
	default:
	}
	e.nonce.Store(&nonce)
	// Disarm a beat AFTER returning, but ONLY if it is still OUR nonce: a prior
	// attempt's timer must not wipe a live retry's nonce (which would relay the
	// retry's nonce into the local service and time the check out). A nonce still
	// in flight past our timeout is recognized and dropped, not forwarded.
	defer time.AfterFunc(2*time.Second, func() { e.nonce.CompareAndSwap(&nonce, nil) })

	conn, err := e.t.DialClusterTimeout(net.JoinHostPort(e.spec.Name, e.spec.ClusterPort), d)
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "refused") {
			return fmt.Errorf("%s resolves inside the cluster but %s:%s refuses the connection - either the "+
				"agent image predates -s (its sshd bound the loopback: update the agent image), or the name "+
				"resolves to another container that doesn't listen on that port",
				e.spec.Name, e.spec.Name, e.spec.ClusterPort)
		}
		return fmt.Errorf("%s is not reachable inside the cluster (%v) - declare the name on the agent "+
			"(a network alias in your stack file, or a Service selecting the agent pod on Kubernetes)",
			e.spec.Name, err)
	}
	defer conn.Close()
	if _, err := conn.Write(nonce); err != nil {
		return fmt.Errorf("%s:%s answered but the check could not complete: %v",
			e.spec.Name, e.spec.ClusterPort, err)
	}
	select {
	case <-e.hit:
		return nil
	case <-time.After(3 * time.Second):
		return errors.New(e.spec.Name + ":" + e.spec.ClusterPort +
			" is answered by something else - the real service still running in the stack " +
			"(DNS round-robins between it and you), another session exposing it, or a very slow path")
	}
}
