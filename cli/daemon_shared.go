//go:build darwin || windows

package main

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/softwarity/plug/cli/internal/tun"
	"github.com/softwarity/plug/cli/internal/tunnel"
)

// globalKey is the pseudo-cluster key under which the ONE global datapath (a detached
// daemon on macOS, an SCM service on Windows) holds the datapath for ALL clusters and
// routes each flow to the right tunnel by PID at connect (docs/multicluster.md). No
// real cluster key is ever "@global".
const globalKey = "@global"

// tunnelGrace keeps a cluster's tunnel open briefly after its last client goes away,
// so back-to-back `plug`s of that cluster reuse it (a ~0.2 s run) instead of
// re-dialing (~1 s). Idle timers live here; the datapath as a whole is still reaped
// after globalKey's longer grace once no cluster has any client at all.
const tunnelGrace = 20 * time.Second

// clusterReadyWait is how long a launch waits for the daemon to have its
// cluster's tunnel up before running the command anyway. Short of the dial
// timeout on purpose: a cluster that is down is reported by the session
// itself, with the daemon's recorded reason, not by a launcher that hung.
const clusterReadyWait = 12 * time.Second

var tunnelIdleSince = map[string]time.Time{}

// Clusters whose agent refused every key we have, and when it last said so. The
// reconcile ticker runs three times a second; a permanent refusal must not
// become three handshakes a second for the length of a working day.
var authRefused = map[string]time.Time{}

// How long to take an agent at its word before asking again. Long enough that a
// refusal is not a load generator, short enough that enrolling a key does not
// mean hunting down a daemon to restart.
const authRetryAfter = 60 * time.Second

// A key waiting for a member is the one refusal expected to change soon: the
// member accepts, the newcomer runs plug again, and a minute of the old answer
// would read as an accept that did not work. Asked again sooner; the agent
// writes a retried request back at most once a minute, so this costs a
// handshake, not a store write.
const pendingRetryAfter = 5 * time.Second

// retryAfter is how long a refusal is taken at its word.
func retryAfter(err error) time.Duration {
	var af *tunnel.AuthFailure
	if errors.As(err, &af) {
		if _, _, pending := af.Pending(); pending {
			return pendingRetryAfter
		}
	}
	return authRetryAfter
}

// authRetryIn is, per refused cluster, how long its refusal stands (retryAfter).
var authRetryIn = map[string]time.Duration{}

// The clusters that had a live client at the previous tick. A cluster coming
// back is someone running plug for it again, and that is when a refusal is
// worth asking about again: on an agent that admits by approval, the newcomer
// refused a minute ago runs plug once more right after a member accepted the
// key, and must not be told the old answer for the rest of the minute.
var activeLastTick = map[string]bool{}

// askAgainOnReturn forgets the refusal of a cluster that had no client at the
// previous tick (see activeLastTick).
func askAgainOnReturn(key string) {
	if !activeLastTick[key] {
		delete(authRefused, key)
	}
}

// applyDial records a finished dial. Called only from the reconcile goroutine,
// so every map it touches has a single owner.
func applyDial(ct *tun.ClusterTransports, tunnels map[string]*tunnel.Transport, r dialOutcome) {
	if r.err != nil {
		// A refusal from this machine's own guards (a key that is absent, not
		// the client's, or outside its profile) will not change until a file
		// does, exactly like an agent's refusal of the key: back off the same
		// way, or it becomes three log lines a second for the rest of the day.
		if tunnel.IsAuthFailure(r.err) || isLocalRefusal(r.err) {
			authRefused[r.key] = time.Now()
			authRetryIn[r.key] = retryAfter(r.err)
		}
		info("daemon: connect %s: %v", r.key, r.err)
		tun.MarkClusterError(r.key, r.err.Error()) // surface the reason to a waiting launcher
		return
	}
	if _, have := tunnels[r.key]; have {
		// Two dials for one cluster cannot happen through dialSet, but a cluster
		// that went away and came back between the dial and its result can. Keep
		// the one already installed and close the latecomer rather than leak it.
		r.tr.Close()
		return
	}
	delete(authRefused, r.key)
	tunnels[r.key] = r.tr
	ct.Set(r.key, r.tr)
	tun.ClearClusterError(r.key)
	// Before the launcher is told the tunnel is ready: the names this cluster
	// holds were answered NXDOMAIN until now (a newcomer refused a minute ago,
	// a session started before its cluster was reachable), and the system
	// resolver keeps a negative answer longer than plug's own five seconds
	// when a name keeps failing. Asked again, they are found.
	flushSystemDNS()
	tun.MarkClusterReady(r.key)
	info("daemon: tunnel up for %s (system resolver cache cleared)", r.key)
}

// flushSystemDNS is tun.FlushSystemDNS, replaceable by a test.
var flushSystemDNS = tun.FlushSystemDNS

// dialSet tracks which clusters have a dial in flight, so the reconcile loop can
// start one and move on instead of waiting for it.
//
// The loop ticks three times a second and used to dial inline, with a 15s
// timeout on the dial. A cluster whose agent was down parked the WHOLE loop for
// those fifteen seconds: no other cluster got its tunnel, no dead tunnel got
// closed, and the next tick simply waited. On a machine running several agents -
// the only machine this loop exists for - one of them being unreachable froze
// the rest.
//
// The set is what stops the other failure that shape invites: at three ticks a
// second, a dial that takes fifteen seconds to fail would have forty-five copies
// of itself running by the time the first one gave up.
type dialSet struct {
	mu sync.Mutex
	in map[string]bool
}

func newDialSet() *dialSet { return &dialSet{in: map[string]bool{}} }

// begin runs f for key unless a run for that key is already going, and forgets
// the key when it ends. Returns whether it started one.
func (d *dialSet) begin(key string, f func()) bool {
	d.mu.Lock()
	if d.in[key] {
		d.mu.Unlock()
		return false
	}
	d.in[key] = true
	d.mu.Unlock()
	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.in, key)
			d.mu.Unlock()
		}()
		f()
	}()
	return true
}

// current is the clusters being dialled now.
func (d *dialSet) current() map[string]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.in)
}

func (d *dialSet) running(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.in[key]
}

// dialOutcome carries a finished dial back to the goroutine that owns `tunnels`.
// Every map in this file is touched by the reconcile goroutine and only by it;
// the dial itself is all that runs elsewhere.
type dialOutcome struct {
	key string
	tr  *tunnel.Transport
	err error
}

var (
	dials   = newDialSet()
	dialOut = make(chan dialOutcome, 32)
)

// dialClusterTunnel is dialTunnel, replaceable by a test: reconcile is the loop
// that decides which tunnels the daemon holds, and its rules (one dial in flight
// per cluster, a refusal taken at its word, a tunnel held through its grace) are
// worth checking against an agent that answers on cue.
var dialClusterTunnel = dialTunnel

// reconcileOnce opens a tunnel for each active cluster missing one and closes
// tunnels whose cluster no longer has a live client. Each open/close flips the
// cluster's ready marker so `plug -p X <cmd>` can wait for its own tunnel.
// Shared by macOS and Windows (both hold ONE datapath + a tunnel per active
// cluster; only the process model, a detached daemon vs an SCM service,
// differs).
//
// It dials inline (wait=true), which is what the FIRST call wants: the daemon
// signals ready once the cluster that started it has its tunnel, so a `plug
// <cmd>` waiting behind it does not race the first connect. Every later call
// comes from the ticker, through reconcile with wait=false.
func reconcileOnce(ct *tun.ClusterTransports, tunnels map[string]*tunnel.Transport) {
	reconcile(ct, tunnels, true)
}

func reconcile(ct *tun.ClusterTransports, tunnels map[string]*tunnel.Transport, wait bool) {
	// Read before the results are: a dial that ends between the two has sent a
	// result this tick does not see, and would be started a second time. One
	// that is not in flight here has its result in the channel already.
	inFlight := dials.current()
	// Whatever finished since the last tick, applied here rather than in the
	// goroutine that dialled: `tunnels`, `authRefused` and the marker calls all
	// belong to this one.
	for draining := true; draining; {
		select {
		case r := <-dialOut:
			applyDial(ct, tunnels, r)
		default:
			draining = false
		}
	}
	dropRefused(ct, tunnels)
	active := map[string]bool{}
	for _, key := range tun.ActiveClusters() {
		active[key] = true
		askAgainOnReturn(key)
		if _, have := tunnels[key]; have {
			continue
		}
		host, port := splitClusterKey(key)
		// The daemon holds the tunnel, but the IDENTITY is the client's: it
		// registered the profile key it wants offered. Dialling without it meant
		// the built-in key alone, and an enrolled developer refused.
		if refusedAt, seen := authRefused[key]; seen {
			// An agent that refused these keys will refuse them again. Retrying
			// three times a second turned a stated reason ("key … is not
			// authorized") into a session that merely felt slow and then failed
			// somewhere else entirely. Re-check rarely, in case a key was enrolled
			// while this daemon kept running.
			wait, known := authRetryIn[key]
			if !known {
				wait = authRetryAfter
			}
			if time.Since(refusedAt) < wait {
				continue
			}
		}
		keyFile, marker := tun.ClusterKeyFileFrom(key)
		// Whose key is it meant to be? The path came out of a directory users can
		// write; the marker beside it carries an owner the system recorded. On
		// Windows that is the difference between reading a user's own key and
		// reading whatever file they named, as the machine account. The dial
		// reads the key and refuses it there, on the file it opened
		// (readKeyFile), and a refusal is this cluster's failure to dial,
		// recorded like one: the waiting launcher reads the reason, the other
		// clusters keep their tunnels.
		cfg := config{host: host, port: port, key: keyFile, keyOwner: profileOfFileOwner(marker)}
		if wait {
			tr, err := dialClusterTunnel(cfg)
			applyDial(ct, tunnels, dialOutcome{key: key, tr: tr, err: err})
			continue
		}
		// Started and left to run. The dial carries a 15s timeout, and holding
		// the loop for it meant every OTHER cluster waited on the one that was
		// down: no tunnel opened, no dead tunnel closed, the next tick simply
		// late. dialSet is what keeps three ticks a second from piling up
		// forty-five copies of the same failing dial.
		k := key
		if inFlight[k] {
			continue
		}
		dials.begin(k, func() {
			tr, err := dialClusterTunnel(cfg)
			dialOut <- dialOutcome{key: k, tr: tr, err: err}
		})
	}
	activeLastTick = active
	keys := make([]string, 0, len(active))
	for k := range active {
		keys = append(keys, k)
	}
	ct.SetActive(keys)
	for key := range tunnels {
		if active[key] {
			delete(tunnelIdleSince, key) // in use - reset the idle timer
			continue
		}
		// No live client. Hold the tunnel through tunnelGrace so back-to-back `plug`s
		// of the same cluster reuse it instead of paying a fresh dial each time.
		if tunnelIdleSince[key].IsZero() {
			tunnelIdleSince[key] = time.Now()
			continue
		}
		if time.Since(tunnelIdleSince[key]) < tunnelGrace {
			continue
		}
		dropTunnel(ct, tunnels, key)
		info("daemon: tunnel down for %s", key)
	}
}

// dropRefused drops every tunnel the agent cut and refuses back (a revoked
// key), and records the refusal like a first dial's, so the next plug says why
// instead of running on a tunnel that cannot carry it.
//
// Every tunnel, not only those with a client attached at this tick. The
// refusal is learnt when a flow finds the connection cut and re-dials, and the
// session that sent it often ends at once, its flow failed, before the next
// tick: looked for among the clusters in use, the refusal was never seen, the
// tunnel stayed "ready" through its grace, and every plug run meanwhile started
// on it and failed without a word.
func dropRefused(ct *tun.ClusterTransports, tunnels map[string]*tunnel.Transport) {
	for key, tr := range tunnels {
		if err := tr.Refused(); err != nil {
			dropTunnel(ct, tunnels, key)
			applyDial(ct, tunnels, dialOutcome{key: key, err: err})
		}
	}
}

// dropTunnel closes and forgets the tunnel held for key.
func dropTunnel(ct *tun.ClusterTransports, tunnels map[string]*tunnel.Transport, key string) {
	tun.UnmarkClusterReady(key)
	ct.Remove(key)
	if tr := tunnels[key]; tr != nil {
		tr.Close()
	}
	delete(tunnels, key)
	delete(tunnelIdleSince, key)
}

// splitClusterKey takes a cluster key apart. A key is host + ":" + port, as
// every client writes it, and the host may be an IPv6 literal, which is colons
// all the way: net.SplitHostPort wants it bracketed and refused it, and the
// whole key was then dialled as a host with no port. The port is what follows
// the LAST colon.
func splitClusterKey(key string) (host, port string) {
	i := strings.LastIndexByte(key, ':')
	if i < 0 {
		return key, ""
	}
	return key[:i], key[i+1:]
}

// reconcileLoop keeps the tunnel set matching the live clusters until stop is
// closed. It polls often so a just-registered client's tunnel opens
// near-instantly (that open is what the launcher waits on); tunnelGrace, not
// the tick, governs how long an idle tunnel lives. It returns a channel closed
// when the loop has REALLY finished, which the teardown must wait on before
// touching `tunnels`.
//
// Closing stop is not enough: a tick already in flight can sit inside
// dialTunnel for the whole dial timeout, and it writes to the map on the way
// out. Tearing down concurrently was a plain data race - "concurrent map
// iteration and map write" kills the process, and this one runs as root holding
// the machine's DNS, so it died before restoring the resolver. The race
// detector, now on in CI, is what keeps this honest.
func reconcileLoop(ct *tun.ClusterTransports, tunnels map[string]*tunnel.Transport, stop <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(300 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				reconcile(ct, tunnels, false)
			}
		}
	}()
	return done
}

// reapGlobal stops the datapath once no cluster has had a live client for grace -
// long enough to ride through a kill+relaunch of a process.
func reapGlobal(dp *tun.Datapath, stop <-chan struct{}) {
	tk := time.NewTicker(2 * time.Second)
	defer tk.Stop()
	reapWhenIdle(dp, stop, tk.C, 30*time.Second,
		func() int { return len(tun.ActiveClusters()) }, markStopping)
}

// markStopping sets or clears the marker launchers read (tun.MarkDaemonStopping).
func markStopping(on bool) {
	if on {
		tun.MarkDaemonStopping()
	} else {
		tun.ClearDaemonStopping()
	}
}

// reapWhenIdle is reapGlobal with its clocks, its count of clients and its
// marker injected, the way keepaliveOn is: the rule is what matters, and
// waiting thirty real seconds to exercise it is how a slow suite is born.
//
// The marker goes up BEFORE the last count. A plug that registers before it is
// seen by that count, and the stop is called off; one that registers after it
// finds the marker and waits for this datapath to be gone (awaitStoppedDaemon).
// Either way no launcher meets a datapath that is going away and takes it for
// one that serves.
func reapWhenIdle(dp interface{ Stop() }, stop <-chan struct{}, tick <-chan time.Time, grace time.Duration,
	clients func() int, mark func(on bool)) {
	var emptySince time.Time
	for {
		select {
		case <-stop:
			return
		case now := <-tick:
			if clients() > 0 {
				emptySince = time.Time{}
				continue
			}
			if emptySince.IsZero() {
				emptySince = now
				continue
			}
			if now.Sub(emptySince) < grace {
				continue
			}
			mark(true)
			if clients() > 0 {
				mark(false)
				emptySince = time.Time{}
				continue
			}
			dp.Stop()
			return
		}
	}
}

// daemonStopWait bounds how long a launcher waits for a stopping datapath to be
// gone. Its teardown restores the resolver and closes the tunnels, a second or
// two; a marker still there after this is one a crashed daemon left, and the
// next daemon clears it as it starts.
const daemonStopWait = 15 * time.Second

// awaitStoppedDaemon waits, after this launcher registered, while a datapath
// that decided to stop is still going away, so the launcher then starts a fresh
// one instead of running its command on the one being taken down.
func awaitStoppedDaemon(stopping func() bool, wait time.Duration) {
	deadline := time.Now().Add(wait)
	for stopping() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
}

// closeAll drops every tunnel. The caller MUST have waited for reconcileLoop's
// done channel first - nothing else guards this map.
func closeAll(ct *tun.ClusterTransports, tunnels map[string]*tunnel.Transport) {
	for key, tr := range tunnels {
		tun.UnmarkClusterReady(key)
		ct.Remove(key)
		tr.Close()
		delete(tunnels, key)
	}
}

// liveSessions and waitClusterReady lived in two files each, byte for byte the
// same, one under //go:build darwin and one under //go:build windows, while the
// tag this file already carries covers both. They read tun.ActiveClusters,
// tun.LiveClients, tun.ClusterReady and tun.ClusterError, every one of which is
// itself declared for darwin || windows: there was never anything per-platform
// about either.
//
// The copies had already started to drift, in the way duplication drifts: the
// darwin one had grown a paragraph explaining why it reports the daemon's
// recorded reason, and the windows one had the code without the explanation.

// liveSessions counts the clients currently attached across every live cluster.
func liveSessions() int {
	n := 0
	for _, k := range tun.ActiveClusters() {
		n += tun.LiveClients(k)
	}
	return n
}

// waitClusterReady blocks until the daemon has the tunnel up for this cluster,
// then gets out of the way. It gives up after clusterReadyWait and starts
// anyway: a session that cannot reach the cluster yet is still worth running,
// and the alternative is refusing to start over a tunnel that may be seconds
// away.
//
// The daemon records WHY it could not open the tunnel (agent unreachable, host
// key, and so on). Saying it here is what turns "not ready" into something the
// person can act on; without it every failure looked the same.
func waitClusterReady(key string) {
	deadline := time.Now().Add(clusterReadyWait)
	for time.Now().Before(deadline) {
		if tun.ClusterReady(key) {
			return
		}
		// Short: this is a stat, and what it waits for is the daemon's own
		// tick, so every millisecond here is one added to each start.
		time.Sleep(25 * time.Millisecond)
	}
	if msg := tun.ClusterError(key); msg != "" {
		info("cluster %s: %s", key, msg)
		return
	}
	info("cluster %s: tunnel not ready yet - starting anyway", key)
}

// doctorSessions reports the registry view: which clusters have live clients.
// Identical in the darwin and windows doctors, because the registry it reads is
// itself shared. Linux has its own, saying there is nothing machine-wide to
// report, which is true there: each launch owns a private datapath.
func doctorSessions(add func(check)) {
	keys := tun.ActiveClusters()
	if len(keys) == 0 {
		add(check{area: "local", name: "sessions", status: stOK, detail: "none running"})
		return
	}
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s (%d)", k, tun.LiveClients(k)))
	}
	add(check{area: "local", name: "sessions", status: stOK, detail: strings.Join(parts, " · ")})
}
