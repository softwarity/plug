// Package tunnel implements the plug data path: an SSH transport to the agent
// (this file). Every outbound flow (and DNS, over TCP) becomes an SSH
// direct-tcpip channel, so sshd itself opens the real connection from inside
// the cluster - no server code of ours, and no sshuttle/Python.
//
// The transport self-heals: a keepalive keeps the single SSH connection warm
// and detects its death fast, and a dead connection is transparently re-dialed
// on the next use (and proactively by the keepalive). So an idle NAT/VPN/LB
// drop no longer requires restarting plug.
package tunnel

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// clusterResolver is the Docker/Swarm embedded DNS, reachable over TCP from
// inside the agent.
const clusterResolver = "127.0.0.11:53"

const (
	keepaliveEvery   = 15 * time.Second // ping cadence: keep NAT/LB/VPN paths warm, detect death
	keepaliveTimeout = 8 * time.Second  // a reply slower than this means the path is DEAD, not slow
	keepaliveMisses  = 2                // consecutive misses before reconnecting (tolerate one blip)
	channelTimeout   = 10 * time.Second // bound a single direct-tcpip channel open
)

// A var rather than a const, and only so a test can shorten it: proving that a
// silent agent does not hang plug forever means actually waiting for this, and
// fifteen seconds of a test suite to assert one deadline is a bad trade. Nothing
// in the shipped paths writes to it.
var dialTimeout = 15 * time.Second // TCP connect AND the SSH handshake, see dial()

// Logf is where the data paths report progress; set by the caller.
type Logf func(format string, a ...any)

var errClosed = errors.New("tunnel: transport closed")

// Transport is a self-healing SSH connection to the agent, used as a demux for
// outbound cluster traffic. It is safe for concurrent use: ssh.Client
// multiplexes channels over the one connection, and the reconnect path is
// mutex-guarded.
type Transport struct {
	host, port, user string
	keys             [][]byte
	knownHosts       string
	logf             Logf

	mu     sync.Mutex
	client *ssh.Client
	closed bool
	// connected remembers that a client was once live, which is what tells a
	// RE-connection from the first one. The client field cannot answer it: the
	// keepalive path clears it before re-dialling.
	connected bool
	done      chan struct{}
	// dialing is the dial in flight, if any. Everyone who finds the transport
	// dead waits on this ONE dial, outside the mutex, instead of holding the
	// mutex through it; see reconnectCtx.
	dialing *dialAttempt

	// resolveUnsupported remembers an agent that predates the `resolve` verb
	// (it answered "unknown command") - asked once, then every later name
	// check skips the round-trip and falls back to minting.
	resolveUnsupported atomic.Bool

	// resolveMute is the connection that let a name question go unanswered,
	// while it is still the current one: see ResolveInCluster.
	resolveMute atomic.Pointer[ssh.Client]

	// agentVer is the version the agent reported when this transport last
	// looked. An update to the agent restarts it, every session reconnects by
	// itself, and the version it answers afterwards is the new one - comparing
	// the two is how a running session finds out it is now the older side.
	agentVer atomic.Value // string

	// admission is what an agent that admits by approval said when it let this
	// connection in: "welcome" for the first member. See Welcomed.
	admission atomic.Value // string

	// refused is the agent's refusal of this machine's keys on a RE-connection
	// (a member revoked, a key withdrawn), the *AuthFailure. See Refused.
	refused atomic.Pointer[AuthFailure]

	// session is the run this transport presents to the agent on every
	// connection, closedBy the agent ending it, onClosed who to tell (under
	// mu). See session.go.
	session  Session
	closedBy atomic.Pointer[ClosedError]
	onClosed []func(error)
}

// Refused reports that the agent refused this machine's keys when the
// transport tried to reconnect: the connection was cut because the key is no
// longer let in, and every later dial will be refused the same way. nil while
// the transport has never been refused. A holder of the transport (the shared
// datapath daemon) drops it on this, and records the refusal as it would a
// first dial's, so the next plug says why instead of failing in silence.
func (t *Transport) Refused() error {
	if af := t.refused.Load(); af != nil {
		return af
	}
	// The agent ending the connection on purpose (a key withdrawn, told before
	// the refusal could be) is as final, and said in the agent's own words.
	if ce := t.closedBy.Load(); ce != nil {
		return ce
	}
	return nil
}

// Welcomed reports that this connection made its key the first member of an
// agent that admits by approval.
func (t *Transport) Welcomed() bool {
	s, _ := t.admission.Load().(string)
	return s == admissionWelcome
}

// Dial opens the SSH transport to the agent as the tunnel user. keys are the
// private keys to offer, in order: a profile's personal key first when it has
// one, then the key built into the binary. SSH tries them in turn and the agent
// picks the one it knows, so generating a personal key never cuts you off from a
// cluster that does not do key authentication yet.
//
// The agent host key is pinned on first use (TOFU) in knownHostsPath and
// verified on every later connect; pass "" to skip pinning. logf (may be nil)
// receives reconnect/keepalive notices.
func Dial(host, port, user string, keys [][]byte, knownHostsPath string, logf Logf) (*Transport, error) {
	return DialSession(host, port, user, keys, knownHostsPath, logf, Session{})
}

// DialSession is Dial for a connection that belongs to a run: every connection
// it makes, the first and each reconnect, presents s to the agent (session.go).
func DialSession(host, port, user string, keys [][]byte, knownHostsPath string, logf Logf, s Session) (*Transport, error) {
	t := &Transport{
		host: host, port: port, user: user, keys: keys,
		knownHosts: knownHostsPath, logf: logf,
		done:    make(chan struct{}),
		session: s,
	}
	if _, err := t.reconnectFrom(nil); err != nil {
		return nil, err
	}
	go t.keepalive()
	return t, nil
}

func (t *Transport) note(format string, a ...any) {
	if t.logf != nil {
		t.logf(format, a...)
	}
}

// DialSSH is ssh.Dial with the handshake ACTUALLY bounded, and every dial plug
// makes goes through it.
//
// ssh.ClientConfig.Timeout does not do what it looks like it does: x/crypto
// hands it to net.DialTimeout and stops there. NewClientConn sets no deadline of
// any kind, so the banner exchange, the key exchange and the authentication that
// follow are unbounded. An agent that completes the TCP handshake and then says
// nothing - a container still starting, a load balancer holding a socket open to
// a dead backend, a filter that accepts SYN and drops the rest - held plug for
// ever: alive, silent, and having never run the command it was given.
//
// The deadline covers the whole handshake and is CLEARED the moment it succeeds.
// That second half matters as much as the first: left in place it would kill
// every session `timeout` later, which is a worse bug than the one being fixed.
//
// Exported because the launcher dials the agent too, twice, before any of this
// package is involved - to ask its version and to fetch the core - and those
// dials had the same hole. One bounded dial, used by all three.
func DialSSH(addr string, cfg *ssh.ClientConfig, timeout time.Duration) (*ssh.Client, error) {
	return dialSSHWith(addr, cfg, timeout, nil)
}

// dialSSHWith is DialSSH with the agent's global requests handed to handle
// first (session.go); nil leaves them all to x/crypto.
func dialSSHWith(addr string, cfg *ssh.ClientConfig, timeout time.Duration, handle func(*ssh.Request) bool) (*ssh.Client, error) {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		conn.Close()
		return nil, err
	}
	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = sc.Close()
		return nil, err
	}
	if handle != nil {
		reqs = filterRequests(reqs, handle)
	}
	return ssh.NewClient(sc, chans, reqs), nil
}

// dial establishes a fresh SSH client to the agent.
func (t *Transport) dial() (cl *ssh.Client, agentVersion string, err error) {
	// Every key must parse. A key that was configured on purpose and cannot be
	// read is a mistake worth naming, not something to skip quietly: dropping it
	// would authenticate as somebody else (the embedded key) and the human would
	// never learn their own key is unusable.
	signers := make([]ssh.Signer, 0, len(t.keys))
	for i, k := range t.keys {
		signer, err := ssh.ParsePrivateKey(k)
		if err != nil {
			return nil, "", fmt.Errorf("parsing private key %d of %d: %w", i+1, len(t.keys), err)
		}
		signers = append(signers, signer)
	}
	if len(signers) == 0 {
		return nil, "", fmt.Errorf("no private key to authenticate with")
	}
	addr := net.JoinHostPort(t.host, t.port)
	var adm admissionExchange
	cfg := &ssh.ClientConfig{
		User: t.user,
		// Keyboard-interactive comes second and is only ever reached on an agent
		// that admits by approval: it offers that step after a key it does not
		// know has signed, and every other agent never offers it at all.
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signers...), ssh.KeyboardInteractive(adm.answer)},
		HostKeyCallback: tofuHostKey(t.knownHosts, addr, t.note),
		Timeout:         dialTimeout,
	}
	client, err := dialSSHWith(addr, cfg, dialTimeout, t.serverRequest)
	if err != nil {
		if isAuthFailure(err) {
			return nil, "", &AuthFailure{Addr: addr, Err: err, Offered: fingerprints(signers), Admission: adm.said()}
		}
		return nil, "", fmt.Errorf("ssh to %s: %w", addr, err)
	}
	if t.session.ID != "" {
		said, closed, herr := hello(client, t.session, helloTimeout)
		switch {
		case closed != "":
			client.Close()
			return nil, "", &ClosedError{Addr: addr, Reason: closed}
		case herr != nil:
			client.Close()
			return nil, "", fmt.Errorf("ssh to %s: %w", addr, herr)
		}
		agentVersion = said
	}
	if said := adm.said(); said != "" {
		t.admission.Store(said)
	}
	return client, agentVersion, nil
}

// AuthFailure is the agent refusing every key we hold. It is separated from
// every other dial error because it is the only one that will not fix itself:
// a refused key stays refused until somebody enrols it, so retrying is not
// resilience, it is noise that buries the reason.
type AuthFailure struct {
	Addr    string
	Err     error
	Offered []string // fingerprints, in the order they were presented
	// Admission is what an agent that admits by approval said about the key,
	// empty from every other agent (see admissionExchange).
	Admission string
}

func (e *AuthFailure) Error() string {
	msg := fmt.Sprintf("%s refused every key offered (%s)", e.Addr, strings.Join(e.Offered, ", "))
	switch {
	case e.NeedsOwnKey():
		msg += ": this cluster admits its members by approval, and plug needs a key of its own for it"
	case e.Admission != "":
		if short, _, ok := e.Pending(); ok {
			msg += ": this cluster admits its members by approval, and key " + short + " is waiting for a member to accept it"
		}
	}
	return msg
}

// Unavailable reports an agent that admits by approval and could not read or
// write its members when this key came: nobody got in, nothing was recorded.
func (e *AuthFailure) Unavailable() bool { return e.Admission == admissionDown }

// NeedsOwnKey reports an agent that admits by approval refusing the key built
// into plug: the caller makes the profile a key of its own and dials again.
func (e *AuthFailure) NeedsOwnKey() bool { return e.Admission == admissionOwnKey }

// Pending reports a key recorded as a request: the part of its fingerprint a
// member types to accept it, and the members to ask.
func (e *AuthFailure) Pending() (short string, members []string, ok bool) {
	f := strings.Fields(e.Admission)
	if len(f) == 0 || f[0] != admissionPending {
		return "", nil, false
	}
	for _, kv := range f[1:] {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "fp":
			short = v
		case "members":
			if v != "" {
				members = strings.Split(v, ",")
			}
		}
	}
	return short, members, short != ""
}

func (e *AuthFailure) Unwrap() error { return e.Err }

// IsAuthFailure reports whether err is an agent refusing our keys.
func IsAuthFailure(err error) bool {
	var af *AuthFailure
	return errors.As(err, &af)
}

// isAuthFailure recognises what x/crypto/ssh says when no method is left. There
// is no typed error to match on: the package returns a plain error whose text is
// "ssh: unable to authenticate, attempted methods […], no supported methods
// remain". Matched on the stable half of that sentence, and wrapped into a type
// so nothing else in plug has to know this.
func isAuthFailure(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unable to authenticate")
}

// fingerprints names the keys actually presented, so a refusal can be matched
// against what `plug pubkey` prints.
func fingerprints(signers []ssh.Signer) []string {
	out := make([]string, 0, len(signers))
	for _, s := range signers {
		out = append(out, ssh.FingerprintSHA256(s.PublicKey()))
	}
	return out
}

// current returns the live client (nil only before the first successful dial).
func (t *Transport) current() *ssh.Client {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.client
}

// LocalAddr is the address this machine reaches the agent FROM, as the tunnel's
// own socket reports it: the address the agent's sshd sees, up to NAT, and so
// the one it writes into a name lease. That is what lets a refusal that says
// "held from 10.1.2.3" be read as "held from here" rather than sending someone
// looking for a colleague. Empty when nothing is connected.
func (t *Transport) LocalAddr() string {
	cl := t.current()
	if cl == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(cl.LocalAddr().String())
	if err != nil {
		return ""
	}
	return host
}

// reconnectFrom swaps in a fresh client, unless another goroutine already
// replaced `stale` (the client the caller found dead). Returns the client to
// use next. It waits for the dial with no patience of its own: the dial is
// bounded twice over by dialTimeout, and Close() releases the wait early.
func (t *Transport) reconnectFrom(stale *ssh.Client) (*ssh.Client, error) {
	return t.reconnectCtx(context.Background(), stale)
}

// dialAttempt is one dial in flight, shared by everyone who needs its result.
type dialAttempt struct {
	done   chan struct{} // closed once the dial has ended, either way
	client *ssh.Client
	err    error
}

// reconnectCtx is reconnectFrom with the caller's own patience.
//
// The dial runs OUTSIDE t.mu, as a single flight. It used to run under it, and
// a dial is the slowest thing this file does: up to dialTimeout for the TCP
// connect and dialTimeout again for the handshake. For those thirty seconds
// every caller of current() queued on the mutex. DialContext stopped honouring
// its context, Exec and LocalAddr hung, Close() waited for a dial it was about
// to throw away, and ResolveInCluster, which the CLI's resolver asks of every
// cluster before answering a bare name, froze name resolution for the whole
// machine on macOS while ONE cluster was reconnecting. The mutex now guards a
// pointer to the attempt and nothing slower: the first caller starts the dial,
// later ones find it in flight and wait on its channel with their own context,
// and the transport's state is touched again only once the dial has ended.
// current() answers at once with what there is, which during a dial is nil.
func (t *Transport) reconnectCtx(ctx context.Context, stale *ssh.Client) (*ssh.Client, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errClosed
	}
	// Ended by the agent: final, whoever asks (session.go).
	if ce := t.closedBy.Load(); ce != nil {
		t.mu.Unlock()
		return nil, ce
	}
	if t.client != nil && t.client != stale {
		cl := t.client
		t.mu.Unlock()
		return cl, nil // someone else already reconnected
	}
	attempt := t.dialing
	if attempt == nil {
		attempt = &dialAttempt{done: make(chan struct{})}
		t.dialing = attempt
		go t.runDial(attempt, stale)
	}
	t.mu.Unlock()
	select {
	case <-attempt.done:
		return attempt.client, attempt.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.done:
		return nil, errClosed // Close() never waits for a dial, and neither does anyone waiting on it
	}
}

// runDial is the single flight: dial with no lock held, then install the
// result under the mutex and wake everyone waiting on it.
func (t *Transport) runDial(a *dialAttempt, stale *ssh.Client) {
	nc, agentVersion, err := t.dial()
	var ce *ClosedError
	if errors.As(err, &ce) {
		// Refused as closed: the notice this connection missed. Recorded
		// outside t.mu, which markClosed takes.
		ce = t.markClosed(ce.Reason)
		err = ce
	}
	t.mu.Lock()
	t.dialing = nil
	switch {
	case ce != nil:
	case err != nil:
		// Refused, not unreachable: said once, and kept for whoever holds this
		// transport. Retrying is harmless (it is how a key accepted again comes
		// back), but a session that only ever sees its flows fail has no way to
		// learn that its key was revoked.
		var af *AuthFailure
		if errors.As(err, &af) && t.refused.Swap(af) == nil {
			t.note("%v", err)
		}
	case t.closed:
		// Close() ran while this dial was in flight. It found no client to
		// close, so this one is ours to close: a transport that was told to go
		// away must not come back holding a fresh connection nobody will end.
		nc.Close()
		nc, err = nil, errClosed
	default:
		if stale != nil {
			stale.Close()
		}
		// Announced on the strength of having been connected BEFORE, not on
		// holding a stale client to close. The keepalive path always arrives
		// here with nil: it calls dropDead first, which closes the dead client
		// and clears the field. So the one reconnect the user never asked for,
		// the one after a laptop wakes or a VPN blinks, was the one that said
		// nothing. They saw "agent unreachable" when the re-dial failed and
		// silence when it worked, which reads like the outage never ended. A -s
		// session was covered by a substitute line from socks_run.go, which is
		// probably why this went unnoticed.
		if t.connected {
			t.note("agent connection re-established")
		}
		t.refused.Store(nil)
		t.connected = true
		t.client = nc
		if agentVersion != "" {
			go t.agentVersionIs(agentVersion)
		}
	}
	a.client, a.err = nc, err
	t.mu.Unlock()
	close(a.done)
}

// agentVersionIs records the version the agent said it is with its yes to this
// connection's hello, and says so when that is not the one this transport
// knew it by: an update restarts the agent, every session reconnects by
// itself, and the version it answers afterwards is the new one. The running
// core cannot become the new version - the launcher picks it once, before
// exec, and this process is holding the user's command at the end of its
// pipes - so the only useful thing to do with the news is to say it.
//
// Runs in its own goroutine, out of the reconnect path, which holds t.mu
// while it installs the client.
//
// The hello is the only place the version comes from. It used to be asked,
// one `version` exec per connection, and the tunnel account has no such verb
// on any agent ever released: the answer was "unknown command", read as "too
// old to say", so this notice was never printed and every connection cost the
// agent a process for nothing. An agent that does not say it with the hello
// is simply not asked.
func (t *Transport) agentVersionIs(now string) {
	was, _ := t.agentVer.Load().(string)
	t.agentVer.Store(now)
	if was == "" || was == now {
		return
	}
	// Once per move and per agent, whichever of a run's connections sees it
	// first: a run holds two of them, and both come back.
	if _, said := movedSaid.LoadOrStore(net.JoinHostPort(t.host, t.port)+" "+was+" "+now, true); said {
		return
	}
	t.note("the agent moved from v%s to v%s - this session keeps running the older core, "+
		"restart it to pick the new one", was, now)
}

// movedSaid is the moves already said in this process (agentVersionIs).
var movedSaid sync.Map

// dropDead closes a client the keepalive confirmed dead and clears it if it is
// still the current one. Closing unblocks the hung SendRequest and errors every
// channel/listener riding it (so the -s serve loops re-arm); clearing it means a
// failed re-dial won't leave callers using the zombie.
func (t *Transport) dropDead(cl *ssh.Client) {
	t.mu.Lock()
	if t.client == cl {
		t.client = nil
	}
	t.mu.Unlock()
	if cl != nil {
		cl.Close()
	}
}

// DialContext opens a connection to addr from inside the cluster via a
// direct-tcpip channel. A dead transport is re-dialed once and the open
// retried, so an idle-dropped connection self-heals without restarting plug.
func (t *Transport) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("tunnel: unsupported network %q", network)
	}
	if ce := t.closedBy.Load(); ce != nil {
		return nil, ce
	}
	cl := t.current()
	if cl == nil {
		var err error
		if cl, err = t.reconnectCtx(ctx, nil); err != nil {
			return nil, err
		}
	}
	conn, err := channelDial(ctx, cl, addr)
	if err == nil {
		return conn, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err() // the caller gave up - not a dead transport
	}
	// A channel REJECTED by the agent (the cluster name doesn't resolve, the port is
	// refused…) means the SSH connection is HEALTHY. Reconnecting on it is not only
	// pointless - it closes the shared connection and tears down every other channel
	// riding it. That turned Windows' constant WPAD/mDNS probes (bare names the agent
	// rejects) into cascading reconnects that killed concurrent `plug` sessions. Surface
	// a rejection as-is, without touching the connection.
	var oce *ssh.OpenChannelError
	if errors.As(err, &oce) {
		return nil, err
	}
	// Otherwise the connection may be dead. Reconnect once and retry, for as
	// long as the caller is still waiting.
	cl2, rerr := t.reconnectCtx(ctx, cl)
	if rerr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if ce := t.closedBy.Load(); ce != nil {
			return nil, ce // the reason the connection went, not its symptom
		}
		return nil, err // surface the original open error
	}
	return channelDial(ctx, cl2, addr)
}

// errClientGone: the connection a channel open was waiting on has ended.
var errClientGone = errors.New("ssh: connection closed while opening a channel")

// gone holds, per client, a channel closed once its connection has ended.
var gone sync.Map // *ssh.Client -> chan struct{}

// goneOf is closed once cl's connection has ended: one watcher per client,
// shared by every dial on it, and forgotten with the client.
//
// x/crypto's mux fails the opens in flight when the connection ends, but an
// open that registers its channel just after that sweep, and writes before
// the socket is closed, waits for an answer that never comes. The agent
// cutting a session lands a flow's open in that window often enough, and the
// open then sat out the caller's whole timeout instead of reconnecting and
// learning why it was cut.
func goneOf(cl *ssh.Client) <-chan struct{} {
	if ch, ok := gone.Load(cl); ok {
		return ch.(chan struct{})
	}
	ch, loaded := gone.LoadOrStore(cl, make(chan struct{}))
	if !loaded {
		go func() {
			_ = cl.Wait()
			close(ch.(chan struct{}))
			gone.Delete(cl)
		}()
	}
	return ch.(chan struct{})
}

// channelDial opens the direct-tcpip channel, with ctx bounding the open so a
// half-dead tunnel fails fast instead of blocking on kernel TCP timeouts.
func channelDial(ctx context.Context, cl *ssh.Client, addr string) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := cl.Dial("tcp", addr)
		ch <- result{c, err}
	}()
	select {
	case <-ctx.Done():
		// cl.Dial may still succeed AFTER we give up - reap that late channel, or
		// every timed-out dial leaks an open direct-tcpip channel on the shared SSH
		// connection. During an outage those pile up and can starve the transport
		// for good: dials then keep timing out even after the service comes back.
		go func() {
			if r := <-ch; r.conn != nil {
				r.conn.Close()
			}
		}()
		return nil, ctx.Err()
	case <-goneOf(cl):
		// The open may still be answered by the sweep: reap it either way.
		go func() {
			if r := <-ch; r.conn != nil {
				r.conn.Close()
			}
		}()
		return nil, errClientGone
	case r := <-ch:
		return r.conn, r.err
	}
}

// DialCluster dials a cluster service:port through the tunnel, bounding the
// channel open with a timeout.
func (t *Transport) DialCluster(addr string) (net.Conn, error) {
	return t.DialClusterTimeout(addr, channelTimeout)
}

// DialClusterTimeout is DialCluster with the open bounded by d instead of the
// datapath default. For probing a name that may not be up YET: a service whose
// backend isn't ready drops the SYN rather than refusing it (a Swarm VIP with
// no running task, a k8s Service with no endpoint), so an early probe cannot
// fail fast - it costs the full timeout to learn nothing. A short budget,
// retried, finds the moment the path opens instead of paying channelTimeout to
// be told it hadn't opened yet. The datapath keeps the long one: there, a slow
// open is a slow service, not a race with provisioning.
func (t *Transport) DialClusterTimeout(addr string, d time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return t.DialContext(ctx, "tcp", addr)
}

// keepalive keeps the single SSH connection warm and, crucially, detects a
// DEAD-BUT-OPEN connection. After a laptop sleep - or a Docker Desktop VM that
// suspends the agent behind its localhost:2222 proxy - the socket can stay
// ESTABLISHED while nothing crosses it end to end. A plain SendRequest then
// BLOCKS FOREVER on a reply that never comes, wedging the keepalive and leaving
// the tunnel a zombie (the bug this fixes). So each ping is bounded by
// keepaliveTimeout; a hung reply is a miss, and keepaliveMisses in a row
// triggers a reconnect - which re-dials the upward path AND re-arms every -s
// forward riding this transport (their Accept() unblocks when the stale client
// closes). One miss is tolerated so a brief blip causes no needless reconnect.
// PLUG_KEEPALIVE_SECS overrides the cadence for the rare exotic link.
func (t *Transport) keepalive() {
	every := keepaliveEvery
	if s := os.Getenv("PLUG_KEEPALIVE_SECS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			every = time.Duration(n) * time.Second
		}
	}
	tk := time.NewTicker(every)
	defer tk.Stop()
	t.keepaliveOn(tk.C, func(cl *ssh.Client) bool { return pingOK(cl, keepaliveTimeout) })
}

// keepaliveOn is the loop itself, with both of its clocks injected: where the
// ticks come from, and what one ping costs. A test driving the real ones would
// pay 15s per tick and 8s per hung reply, so the miss counting - the rule that
// decides when a live session drops its connection and re-dials - could only be
// exercised by waiting, which is how a flaky suite is born. Seam only: keepalive
// passes the real ticker and the real pingOK, and nothing else calls this.
func (t *Transport) keepaliveOn(tick <-chan time.Time, ping func(*ssh.Client) bool) {
	misses := 0
	for {
		select {
		case <-t.done:
			return
		case <-tick:
			cl := t.current()
			if cl == nil {
				misses = 0
				continue
			}
			if ping(cl) {
				misses = 0
				continue
			}
			if misses++; misses < keepaliveMisses {
				continue // tolerate one transient miss
			}
			misses = 0
			// Confirmed dead: close the zombie NOW (unblocks the hung ping and
			// every channel/listener on it) and clear it - so if the re-dial
			// below fails, the next tick sees a nil client and stops pinging the
			// zombie, instead of leaking a goroutine every tick for the whole
			// outage. Then re-dial fresh.
			t.dropDead(cl)
			if _, rerr := t.reconnectFrom(nil); rerr != nil {
				if t.SessionClosed() != nil {
					return // ended by the agent: nothing left to keep alive
				}
				t.note("keepalive: agent unreachable (%v)", rerr)
			}
		}
	}
}

// pinger is the slice of *ssh.Client keepalive needs - an interface so the
// timeout logic is unit-testable without a live sshd.
type pinger interface {
	SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error)
}

// pingOK sends one keepalive and waits at most timeout for the reply. The
// SendRequest runs in its own goroutine: x/crypto/ssh gives no way to cancel it,
// so on a zombie connection it blocks until the connection is finally closed
// (the reconnect does that). The buffered channel lets that goroutine deliver
// its late result and exit without leaking.
func pingOK(p pinger, timeout time.Duration) bool {
	res := make(chan error, 1)
	go func() {
		_, _, err := p.SendRequest("keepalive@openssh.com", true, nil)
		res <- err
	}()
	select {
	case err := <-res:
		return err == nil
	case <-time.After(timeout):
		return false // reply hung - the path is dead
	}
}

// Resolver returns a *net.Resolver that performs lookups against the cluster's
// embedded DNS over the tunnel (DNS over TCP), exactly as a container would.
func (t *Transport) Resolver() *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			// Force TCP: sshd direct-tcpip is stream-only, and the embedded
			// resolver answers DNS over TCP on the same address.
			return t.DialContext(ctx, "tcp", clusterResolver)
		},
	}
}

// Exec runs one agent-side command over an SSH session and returns the first
// line of its combined output. Used by the -s provisioning verbs (serve-name /
// unserve-name): the agent's ForceCommand answers the one-line protocol; an
// OLD agent image runs the command through /bin/sh instead and answers
// "sh: serve-name: not found" - anything off-protocol is an agent that cannot
// serve the verb, and the caller says so rather than guessing.
func (t *Transport) Exec(cmd string) (string, error) {
	out, err := t.execRaw(cmd)
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	return line, nil
}

// ExecAll is Exec for the verbs that answer more than one line - env-of, which
// answers one variable per line. Every verb before it fitted on one line, and
// Exec keeping only the first is what made a workload's environment arrive one
// variable short. The whole output, trailing whitespace trimmed; an "error: …"
// answer is still its first line, which the caller reads as Exec's callers do.
func (t *Transport) ExecAll(cmd string) (string, error) {
	out, err := t.execRaw(cmd)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// execCeiling is the line past which an agent's verb is not slow, it is stuck.
// The slowest one waits three minutes for a workload's pods to roll (a
// stand-in on Kubernetes), and on a busy agent a verb waits its turn behind
// others; ten minutes is past both. Without it a verb that never answered
// held a session's start, or its end, for as long as the connection lived,
// with nothing said.
var execCeiling = 10 * time.Minute

func (t *Transport) execRaw(cmd string) (string, error) {
	if ce := t.closedBy.Load(); ce != nil {
		return "", ce
	}
	cl := t.current()
	if cl == nil {
		var err error
		if cl, err = t.reconnectFrom(nil); err != nil {
			return "", err
		}
	}
	// Asked aside, so that the wait has an end (execCeiling). The session is
	// closed either way: by this goroutine once the verb answered, by the
	// timeout below when it did not, which is also what ends the goroutine.
	type answer struct {
		out []byte
		err error
	}
	var asked atomic.Pointer[ssh.Session]
	done := make(chan answer, 1)
	go func() {
		s, err := cl.NewSession()
		if err != nil {
			done <- answer{nil, err}
			return
		}
		asked.Store(s)
		defer s.Close()
		out, err := s.CombinedOutput(cmd)
		done <- answer{out, err}
	}()
	late := time.NewTimer(execCeiling)
	defer late.Stop()
	var out []byte
	var cerr error
	select {
	case a := <-done:
		out, cerr = a.out, a.err
	case <-late.C:
		if s := asked.Load(); s != nil {
			_ = s.Close()
		}
		// The verb alone: what follows it can be a credential.
		verb, _, _ := strings.Cut(strings.TrimSpace(cmd), " ")
		return "", fmt.Errorf("the agent did not answer %q within %s", verb, execCeiling)
	}
	// The agent answers its own errors as an "error: …" line and exits non-zero,
	// so a non-empty answer IS the answer - cerr adds nothing. But an empty one
	// with an error means the session died before the agent said anything (a
	// teardown over a network that is already gone, typically): reporting that
	// as ("", nil) makes a command that never ran indistinguishable from one
	// that succeeded, and the caller then skips the warning it exists to print.
	if cerr != nil && strings.TrimSpace(string(out)) == "" {
		return "", cerr
	}
	return string(out), nil
}

// Close tears down the transport (and every channel on it) and stops the
// keepalive. It never waits for a dial in flight: closing t.done releases
// whoever is waiting on that dial, and runDial closes whatever the dial brings
// back once it finds the transport closed.
func (t *Transport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	cl := t.client
	t.client = nil
	close(t.done)
	t.mu.Unlock()
	if cl != nil {
		if t.session.ID != "" && t.closedBy.Load() == nil {
			sayBye(cl)
		}
		return cl.Close()
	}
	return nil
}

// tofuHostKey returns a host-key callback that pins the agent's key on first
// sight (trust on first use) in path and verifies it on every later connect,
// a cheap MITM tripwire on top of plug's no-secret transport. With path == ""
// it accepts any key (the previous behaviour).
//
// A CHANGED key is re-pinned and noted, not refused. The agent regenerates its
// host key on EVERY start (ssh-keygen -A), so a changed key is the normal case
// after a cluster or agent restart, not an attack: plug's model is a trusted
// dev cluster, and the install already connects with StrictHostKeyChecking=no.
// Blocking here just forced the user to hand-edit known_hosts after each
// restart, which trained them to ignore the warning. The note is the tripwire:
// a key change on a host you did NOT restart still deserves a glance. Set
// PLUG_STRICT_HOSTKEY=1 to turn that glance into a refusal: a changed key then
// fails the connection with the line to remove, for a cluster whose agent is
// known to keep its key (a persistent volume) or a network that is not trusted.
//
// Every read and write of path goes through readKnownHosts and
// writeKnownHosts, and that matters because this callback runs on EVERY dial,
// which in the macOS daemon means with euid 0, hours or days after the
// launcher checked the path once (guardUserPath). A known_hosts replaced by a
// symlink in between would have had root append to, then rewrite, whatever it
// pointed at. Neither helper follows a link, both require a regular file that
// belongs to the expected owner (SetKnownHostsOwner), and the rewrite lands
// as a rename of a temporary file in the same directory. A file that fails
// those checks is left alone and said so: the connection goes ahead unpinned
// rather than refused, which is what a file that could not be written always
// meant here, and the message names the reason instead of hiding it.
//
// HostKeyCallback is tofuHostKey for callers outside the transport: the
// DOWNLOAD channel, which carries the version, the digest and the binary that
// is then run with privilege, and which pinned nothing at all. Same policy as
// the tunnel, on the same file, so one agent is recorded once and a change is
// noticed wherever it shows up first.
func HostKeyCallback(path, addr string, note Logf) ssh.HostKeyCallback {
	return tofuHostKey(path, addr, note)
}

func tofuHostKey(path, addr string, note func(string, ...any)) ssh.HostKeyCallback {
	if path == "" {
		return ssh.InsecureIgnoreHostKey()
	}
	if note == nil {
		// Logf is documented as optional everywhere else in this package, and this
		// callback calls it on both of its interesting paths - first sight, and a
		// key that changed. A nil one panicked INSIDE the handshake, where the
		// failure reads as a broken connection rather than a missing argument.
		// Found by exporting the callback and passing nil from the first caller
		// that could.
		note = func(string, ...any) {}
	}
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		enc := key.Type() + " " + base64.StdEncoding.EncodeToString(key.Marshal())
		// One reader-then-writer of the file at a time in this process: a run
		// opens several connections at once, and each may pin, re-pin or mark.
		knownHostsMu.Lock()
		defer knownHostsMu.Unlock()
		data, err := readKnownHosts(path)
		if err != nil {
			// Unchecked is what a file that could not be read always meant
			// here, and it is the opposite of what strict mode was turned on
			// for: there, a pin that cannot be read is a refusal like a pin
			// that does not match. It used to let the connection through, so
			// making the file unreadable was enough to switch the check off.
			if strictHostKey() {
				return fmt.Errorf("the agent host key pinned for %s cannot be read (%v), and PLUG_STRICT_HOSTKEY is set: "+
					"refusing to connect unchecked. Put %s right, or remove it to pin the key again", addr, err, path)
			}
			note("known_hosts left alone: %v (the agent host key is neither checked nor pinned this time)", err)
			return nil
		}
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.SplitN(strings.TrimSpace(line), " ", 2)
			if len(f) == 2 && f[0] == addr {
				if f[1] == enc {
					return nil // known and matches
				}
				if strictHostKey() {
					return fmt.Errorf("agent host key for %s changed, and PLUG_STRICT_HOSTKEY is set: refusing to connect. "+
						"If the agent was restarted (it regenerates its host key at every start), remove the line "+
						"starting with %q from %s and connect again; if it was not, something may be sitting "+
						"between this machine and the cluster", addr, addr, path)
				}
				// An agent that said its key is kept (keptRequest) does not
				// come back with another one: refused, unless told otherwise.
				if hostKeyKept(data, addr) && !lenientHostKey() {
					return fmt.Errorf("agent host key for %s changed, and this agent keeps its key with its members: "+
						"refusing to connect. If its members were reset (everybody then asks to be admitted again), "+
						"remove the two lines naming %q from %s and connect again; if they were not, something may be "+
						"sitting between this machine and the cluster. PLUG_STRICT_HOSTKEY=0 connects anyway", addr, addr, path)
				}
				note("agent host key for %s changed (agent restart?) - re-pinned", addr)
				if err := repin(path, data, addr, enc); err != nil {
					note("known_hosts left alone: %v", err)
				}
				return nil
			}
		}
		// First sight: pin it.
		if err := writeKnownHosts(path, string(data)+addr+" "+enc+"\n"); err != nil {
			// Same rule: a key that cannot be pinned is a key that will be
			// "seen for the first time" at every connection.
			if strictHostKey() {
				return fmt.Errorf("the agent host key for %s cannot be pinned (%v), and PLUG_STRICT_HOSTKEY is set: "+
					"refusing to connect to a host whose key would never be checked", addr, err)
			}
			note("could not pin the agent host key: %v", err)
			return nil
		}
		note("pinned agent host key (%s)", ssh.FingerprintSHA256(key))
		return nil
	}
}

// strictHostKey reports whether a changed agent host key must refuse the
// connection. Read at every check rather than once, so a session started with
// the variable sees it, and a test can set it.
func strictHostKey() bool {
	v := os.Getenv("PLUG_STRICT_HOSTKEY")
	return v == "1" || strings.EqualFold(v, "true")
}

// lenientHostKey is the same variable saying the opposite: a changed key is
// pinned again whatever the agent said about keeping it.
func lenientHostKey() bool {
	v := os.Getenv("PLUG_STRICT_HOSTKEY")
	return v == "0" || strings.EqualFold(v, "false")
}

// knownHostsMu serialises this process's reads-then-writes of the pin file.
var knownHostsMu sync.Mutex

// keptMark opens the line that records an agent saying its host key is kept:
// "@kept <addr>". A line of its own, not a word added to the pin, so a core
// from before it existed reads the pin as it always did and carries the line
// along when it rewrites the file.
const keptMark = "@kept"

func hostKeyKept(data []byte, addr string) bool {
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == keptMark && f[1] == addr {
			return true
		}
	}
	return false
}

// markHostKeyKept records, beside the pin, that this agent said its host key
// outlives it. Only an agent that let this client in can say it, on a
// connection whose key was the pinned one or was just pinned. Best effort: a
// record that cannot be written leaves the pin as lenient as it was.
func (t *Transport) markHostKeyKept() {
	if t.knownHosts == "" {
		return
	}
	addr := net.JoinHostPort(t.host, t.port)
	knownHostsMu.Lock()
	defer knownHostsMu.Unlock()
	data, err := readKnownHosts(t.knownHosts)
	if err != nil || hostKeyKept(data, addr) {
		return
	}
	body := string(data)
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	if err := writeKnownHosts(t.knownHosts, body+keptMark+" "+addr+"\n"); err != nil {
		t.note("could not record that %s keeps its host key: %v", addr, err)
		return
	}
	t.note("%s keeps its host key: from now on another key at this address is refused", addr)
}

// repin rewrites path with enc as the pinned key for addr, dropping any stale
// line for that addr (and blank lines). data is the file as readKnownHosts
// returned it, so the rewrite works from the bytes that were checked rather
// than from a second read of a path somebody may have changed meanwhile.
func repin(path string, data []byte, addr, enc string) error {
	var b strings.Builder
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if f := strings.SplitN(t, " ", 2); len(f) == 2 && f[0] == addr {
			continue // drop the old pin for this addr
		}
		b.WriteString(t)
		b.WriteByte('\n')
	}
	b.WriteString(addr + " " + enc + "\n")
	return writeKnownHosts(path, b.String())
}

// knownHostsOwner is the uid known_hosts and its directory must belong to,
// stored as uid+1 so that zero means "not set". See SetKnownHostsOwner.
var knownHostsOwner atomic.Int64

// SetKnownHostsOwner names the account the known_hosts file must belong to
// before this package reads or writes it while holding a privilege it did
// not get from that account. The default is the REAL uid, which under the
// setuid launcher is the person who ran plug; under sudo both uids are 0 and
// the person is SUDO_UID, which the launcher knows and this package does not,
// so it is the launcher's to pass. A negative uid restores the default.
//
// When the effective uid is the real one and nothing was set, no owner is
// checked at all: the kernel already enforces the person's own rights, and
// $HOME is theirs to point wherever they like (the same line guardUserPath
// draws in the launcher).
func SetKnownHostsOwner(uid int) {
	if uid < 0 {
		knownHostsOwner.Store(0)
		return
	}
	knownHostsOwner.Store(int64(uid) + 1)
}

// expectedKnownHostsOwner is the uid to check files against, and whether to
// check at all.
func expectedKnownHostsOwner() (int, bool) {
	if v := knownHostsOwner.Load(); v != 0 {
		return int(v - 1), true
	}
	if os.Geteuid() == os.Getuid() {
		return 0, false
	}
	return os.Getuid(), true
}

// openKnownHosts opens path without following a link and proves, on the
// descriptor it opened, that it is a regular file belonging to the expected
// owner. The Lstat first is for Windows, where the open has no O_NOFOLLOW to
// refuse a link with; on unix the flag makes the open itself refuse, and the
// fstat afterwards is the check that cannot be raced.
func openKnownHosts(path string, flag int) (*os.File, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file (a symlink?) and plug will not follow it", path)
	}
	f, err := os.OpenFile(path, flag|noFollow, 0o600)
	if err != nil {
		return nil, err
	}
	fi, err = f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file (a symlink?) and plug will not follow it", path)
	}
	if uid, check := expectedKnownHostsOwner(); check {
		if owner, _, known := fileOwner(fi); known && owner != uid {
			f.Close()
			return nil, fmt.Errorf("%s belongs to uid %d, not to you (uid %d), and plug is holding a privilege you do not have",
				path, owner, uid)
		}
	}
	return f, nil
}

// readKnownHosts is the file's content, empty when there is no file yet.
func readKnownHosts(path string) ([]byte, error) {
	f, err := openKnownHosts(path, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// writeKnownHosts replaces path with content, through a temporary file in the
// same directory and a rename, so the path is never opened for writing and a
// link planted there is replaced rather than followed. The DIRECTORY is what
// is checked for ownership here, following links on purpose: it is where the
// write lands, and a dotfile directory symlinked into the person's own tree
// must keep working while one pointed at /etc must not. A missing directory
// is created only directly under one the person owns, and handed to them.
func writeKnownHosts(path, content string) error {
	dir := filepath.Dir(path)
	uid, check := expectedKnownHostsOwner()
	gid := -1
	dfi, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		pfi, perr := os.Stat(filepath.Dir(dir))
		if perr != nil {
			return perr
		}
		if check {
			owner, g, known := fileOwner(pfi)
			if known && owner != uid {
				return fmt.Errorf("%s belongs to uid %d, not to you (uid %d): plug will not create %s there as root",
					filepath.Dir(dir), owner, uid, filepath.Base(dir))
			}
			gid = g
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		if check {
			if err := chownTo(dir, uid, gid); err != nil {
				return err
			}
		}
		dfi, err = os.Stat(dir)
	}
	if err != nil {
		return err
	}
	if !dfi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if check {
		owner, g, known := fileOwner(dfi)
		if known && owner != uid {
			return fmt.Errorf("%s belongs to uid %d, not to you (uid %d), and plug is holding a privilege you do not have",
				dir, owner, uid)
		}
		gid = g
	}
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (a symlink?) and plug will not replace it", path)
	}
	tmp, err := os.CreateTemp(dir, ".known_hosts-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if check {
		// Created with euid 0, so it would be root's: hand it to the person
		// before it takes the name, or the next check refuses our own file.
		if err := chownTo(name, uid, gid); err != nil {
			return fail(err)
		}
	}
	if _, err := tmp.WriteString(content); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// ResolveInCluster reports whether name exists in this transport's cluster,
// asked THROUGH the agent (its resolver is where that truth lives): the CLI's
// resolver calls this before minting a fake IP for a bare name, so an absent
// name gets an honest NXDOMAIN instead of a fake that can only ever refuse the
// connect. ok=false means the answer is unusable - an agent that predates the
// verb - and the caller should mint as before (the degradation contract).
//
// A tunnel that cannot answer says so (ok=false) and says it within
// resolveBudget. It used to answer "found" for the cluster: with no client, on
// a session that would not open, past the deadline, on a garbled reply. That
// was meant to keep a reconnecting tunnel from breaking resolution, and what
// it did was vouch for every name asked meanwhile. The checker mints a dotted
// name only on a cluster's yes, precisely because jira.corp or nas.lan may be
// a name of the local network: a yes nobody gave handed those to plug's fake
// range for the whole machine, for as long as the tunnel stayed mute. And the
// deadline covered the answer alone, not the opening of the session, which is
// what a frozen connection never completes: each question then waited on the
// connection itself, well past what a resolver's client waits.
//
// "I do not know" is the answer the checker already has a rule for: a bare
// name is minted as plug always did, a dotted one waits for a cluster's word.
func (t *Transport) ResolveInCluster(name string) (found, ok bool) {
	if t.resolveUnsupported.Load() {
		return true, false
	}
	cl := t.current()
	if cl == nil {
		return false, false
	}
	// A connection that already let one question go unanswered is not asked
	// again while it is the current one: every name looked up meanwhile would
	// wait the whole budget behind it, one after the other, and each would
	// leave a goroutine parked on the same dead socket. The keepalive replaces
	// the connection, or the late answer arrives, and questions resume.
	if t.resolveMute.Load() == cl {
		return false, false
	}
	type res struct {
		out []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		// The session is opened in here, inside the budget.
		sess, err := cl.NewSession()
		if err != nil {
			ch <- res{nil, err}
			return
		}
		defer sess.Close()
		out, oerr := sess.Output("resolve " + name)
		t.resolveMute.CompareAndSwap(cl, nil) // it answers again
		ch <- res{out, oerr}
	}()
	var r res
	select {
	case r = <-ch:
	case <-time.After(resolveBudget):
		t.resolveMute.Store(cl)
		return false, false
	}
	switch ans := strings.TrimSpace(string(r.out)); {
	case ans == "found":
		return true, true
	case ans == "nxdomain":
		return false, true
	case strings.Contains(ans, "unknown command"):
		t.resolveUnsupported.Store(true) // pre-2.2 agent - remember, mint as before
		return true, false
	default:
		return false, false // no session, or an answer that is neither: not a yes
	}
}

// resolveBudget is how long one question to the agent may take, the opening of
// its session included. A var so a test can shorten it.
var resolveBudget = 3 * time.Second
