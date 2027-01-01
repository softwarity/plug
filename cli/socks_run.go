package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/softwarity/plug/cli/internal/tun"
	"github.com/softwarity/plug/cli/internal/tunnel"
)

// knownHostsFor is where this agent's host key is recorded, "" when it should not
// be recorded at all.
//
// TOFU pinning is pointless for a loopback agent (there is no network to
// intercept) and just causes false "host key changed" errors when a local dev
// agent is recreated with a fresh key, so it is skipped for localhost. For real
// hosts, the key is pinned next to the profiles.
//
// Shared by the tunnel and the download channel, so one agent is recorded once.
func knownHostsFor(host string) string {
	if isLoopback(host) {
		return ""
	}
	if shared := tun.SharedKnownHosts(); shared != "" {
		// Windows: a machine-wide, user-writable path (%ProgramData%\plug) shared by
		// the SYSTEM service and the launcher. The service can't pin under the user's
		// home, and its own profile dir isn't user-accessible, so a "host key changed"
		// there could not be reset without admin. Here the user can remove the line.
		return shared
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".plug", "known_hosts")
	}
	return ""
}

// dialTunnel opens the SSH transport to the cluster agent. Shared by coreRun
// (Linux/Windows) and the macOS datapath daemon. coreRun itself is per-OS
// (socks_run_darwin.go / socks_run_other.go): macOS routes through a persistent
// daemon, elsewhere each launch is autonomous.
func dialTunnel(cfg config) (*tunnel.Transport, error) {
	knownHosts := knownHostsFor(cfg.host)
	// The pin file is written by the tunnel package, possibly with euid 0 - same
	// rule as every other write under the user's home (see guardUserPath).
	// As values, not as fatals: this dial is made on somebody's behalf by the
	// shared daemon, the SYSTEM service and the MCP server, and every caller
	// already handles the error it returns (see refusal.go).
	if knownHosts != "" {
		if err := userPathError(knownHosts); err != nil {
			return nil, err
		}
	}
	// The guard above runs once; the tunnel package re-pins on every
	// reconnect, hours later, still as euid 0. It checks the file's owner
	// itself each time, and this is the account it must see: the person's,
	// which under sudo is SUDO_UID and not the real uid of 0.
	tunnel.SetKnownHostsOwner(realUID())
	keys, err := cfg.authKeysErr()
	if err != nil {
		return nil, err
	}
	tr, err := tunnel.DialSession(cfg.host, cfg.port, sshUser, keys, knownHosts, info, cfg.session)
	// An agent that admits by approval refused the key built into plug: give
	// the profile its own and present that one (adoptOwnKey). Once, and only
	// where the profile is known.
	if needsOwnKey(err) && adoptOwnKey(&cfg) {
		if keys, err = cfg.authKeysErr(); err != nil {
			return nil, err
		}
		tr, err = tunnel.DialSession(cfg.host, cfg.port, sshUser, keys, knownHosts, info, cfg.session)
	}
	if err == nil {
		welcome(cfg, tr)
		if cfg.session.ID != "" {
			watchSessionEnd(cfg, tr)
		}
	}
	// The host key is pinned into knownHosts on first connect. Off localhost the
	// dialer may be the setuid daemon (euid 0), which would leave the pin file
	// root-owned under the user's ~/.plug - and the "key changed, remove the line"
	// hint would then point at a file they can't edit without sudo. Hand it back.
	if err == nil && knownHosts != "" {
		chownToUser(knownHosts)
	}
	return tr, explainRefusal(cfg, err)
}

// dialVerbs opens the tunnel account for a question to the agent outside a
// session: the members, an update, doctor's probe, the check after a keygen.
// The agent's host key is checked against the same file and by the same rule as
// a session's tunnel (knownHostsFor). These connections named no file at all on
// Linux and macOS, so nothing was checked: the one that accepts a newcomer's
// key, or tells the agent which image to become, went to whoever answered.
func dialVerbs(host, port string, keys [][]byte) (*tunnel.Transport, error) {
	knownHosts := knownHostsFor(host)
	if knownHosts != "" {
		if err := userPathError(knownHosts); err != nil {
			return nil, err
		}
		// Pinned on first sight, possibly with euid 0: handed back, like the
		// session's own dial does.
		defer chownToUser(knownHosts)
	}
	tunnel.SetKnownHostsOwner(realUID())
	return tunnel.Dial(host, port, sshUser, keys, knownHosts, info)
}

// explainRefusal turns "key SHA256:… is not authorized" into something the
// person can act on.
//
// The agent names the fingerprint it refused, and that is all it can do: it has
// no idea where the key came from. The CLIENT knows, and knowing is the whole
// difference. Someone who ran `plug keygen`, enrolled what `plug pubkey`
// printed, and was then refused by an unfamiliar fingerprint has no way to tell
// that the key they enrolled was never offered at all. Pairing each fingerprint
// with the file it came from says it in one line.
func explainRefusal(cfg config, err error) error {
	var af *tunnel.AuthFailure
	if !errors.As(err, &af) {
		return err
	}
	if msg := admissionRefusal(cfg, af); msg != "" {
		return errors.New(msg)
	}
	names := cfg.authKeyNames()
	var b strings.Builder
	fmt.Fprintf(&b, "the agent at %s refused every key plug offered:", af.Addr)
	for i, fp := range af.Offered {
		src := "an unnamed key"
		if i < len(names) {
			src = names[i]
		}
		fmt.Fprintf(&b, "\n        %s  %s", fp, src)
	}
	if cfg.key == "" {
		b.WriteString("\n      this profile has no key of its own, so only the shared one was offered." +
			"\n      If the cluster enrols developer keys: 'plug keygen', then hand what" +
			"\n      'plug pubkey' prints to whoever operates it")
	} else {
		b.WriteString("\n      what to enrol is exactly what 'plug pubkey' prints for this profile")
	}
	return errors.New(b.String())
}

// How long startExposes insists on a name before calling it unreachable.
//
// The agent answers as soon as the signpost is CREATED, not once it carries
// traffic - and the gap is not free to observe. A Swarm VIP whose task isn't
// running yet, like a k8s Service with no endpoint, DROPS the SYN instead of
// refusing it: an early probe can't fail fast, it hangs for its whole budget.
//
// Both numbers come from measuring the same cluster. Provisioning is wildly
// variable - the same signpost service reached Running in 3s, 8s, 10s, 45s and
// 56s on one Docker Desktop Swarm - so the two failure modes need separating:
//
//   - Probe LENGTH decides what a too-early probe costs. Spending the whole
//     budget in one 10s block bought a single answer, and made even a 3s
//     provisioning wait 11.5s to be noticed. Short probes, close together,
//     catch the path within a beat of it opening.
//   - Probe BUDGET decides what counts as never. It has to clear the slow end
//     of that spread, or a session fails on a name that was merely still
//     coming up - the old 44.5s total sat right in the middle of it, which is
//     exactly when a wait turns into an intermittent error.
//
// The per-probe budget grows toward the ceiling: a name still silent after
// several seconds is less and less likely to be a provisioning race and more
// likely to be genuinely slow, and the late probes must be generous enough not
// to convict a slow link.
//
// Var, not const, so the retry test doesn't have to spend the real budget.
var (
	exposeVerifyBudget = 90 * time.Second       // overall deadline, all attempts
	exposeVerifyFirst  = 750 * time.Millisecond // first attempt's dial budget
	exposeVerifyMax    = 8 * time.Second        // ceiling it doubles up to
	exposeVerifyGap    = 250 * time.Millisecond // pause between attempts
	exposeVerifyNotify = 5 * time.Second        // say we're waiting past this…
	exposeVerifyRenote = 15 * time.Second       // …and again this often
	// The one synchronous probe. Sized to outlast a REJECTION (the cluster
	// answering "that name resolves nowhere" - 75ms measured, and it is the
	// answer worth blocking for), not to outlast provisioning.
	exposeVerifyUpfront = 1 * time.Second
	// How long a re-provisioner waits for the rest of a name's mappings to
	// re-arm before rebuilding the signpost. Re-arms of one wave land within
	// milliseconds of each other (one listenRemote each, on the connection the
	// first one restored); this only has to outlast that.
	rearmSettle = 300 * time.Millisecond
)

// pathVerifier is what verifyExposed needs of an armed mapping - *tunnel.Exposed
// in production, a counter in the test.
type pathVerifier interface {
	Verify(time.Duration) error
}

// errStopped ends a background check because the session is going away - not a
// verdict on the path, and nothing to report.
var errStopped = errors.New("session ending")

// gaveUp says the two things a reader needs: that it kept trying, and what kept
// failing. The second half used to depend on WHERE the loop ran out of time. The
// path after a failed attempt wrapped that attempt's error; the path at the top
// of the next iteration returned "gave up after N of retries" and threw away the
// error it was already holding, leaving a message that says it insisted without
// saying at what. Which path fires is a matter of milliseconds - coverage
// instrumentation on a Windows runner was enough to move it - so a reader got a
// different quality of answer from one run to the next.
//
// No attempt completing at all is the one case with genuinely nothing to name,
// and it says so rather than implying a cause it does not have.
func gaveUp(last error, attempts int) error {
	if last == nil {
		return fmt.Errorf("gave up after %s of retries, with no attempt completing", exposeVerifyBudget)
	}
	// A bare "context deadline exceeded" reads as one unlucky probe, and sends
	// the reader looking for a hiccup rather than for a name that never came up.
	return fmt.Errorf("%w\n      (still failing after %s and %d attempts - the name never carried traffic)",
		last, exposeVerifyBudget, attempts)
}

// verifyExposed proves the mapping's path end to end, retrying while the name
// the agent just created is still being scheduled by the cluster.
//
// stopped is polled between probes: this runs alongside the session, and a check
// outliving it would keep narrating a name nobody is waiting on any more.
func verifyExposed(ex pathVerifier, name string, stopped func() bool) error {
	start := time.Now()
	deadline := start.Add(exposeVerifyBudget)
	budget := exposeVerifyFirst
	// Waiting on someone else's scheduler can take a minute. Silence for that
	// long reads as a hang, so say what is being waited on - and keep saying it,
	// or the first line looks like the last thing that happened before a freeze.
	nextNote := start.Add(exposeVerifyNotify)
	var last error // the most recent failure, so giving up can still name a cause
	for attempt := 1; ; attempt++ {
		if stopped() {
			return errStopped
		}
		left := time.Until(deadline)
		if left <= 0 {
			// Never return nil for "ran out of time" - the caller turns a nil
			// into a verified session.
			return gaveUp(last, attempt-1)
		}
		if now := time.Now(); now.After(nextNote) {
			info("%s: waiting for the cluster name to come up (%s so far) - the agent has provisioned it, "+
				"the cluster is still scheduling it", name, now.Sub(start).Round(time.Second))
			nextNote = now.Add(exposeVerifyRenote)
		}
		err := ex.Verify(min(budget, left))
		if err == nil {
			return nil
		}
		last = err
		if time.Until(deadline) <= 0 {
			return gaveUp(last, attempt)
		}
		budget = min(budget*2, exposeVerifyMax)
		time.Sleep(exposeVerifyGap)
	}
}

// finishExposes is the second half of arming the session's -s mappings (the
// reverse direction), openExposes being the first: they run on a DEDICATED
// transport, so the listeners' lifetime is exactly this session's, even on
// macOS/Windows where the forward datapath lives in a shared daemon.
//
// Everything that can be decided AT ONCE is decided by the two, and fails the
// session: an agent that cannot provision names at all, a port another instance
// already exposes, a name the agent refuses, a workload it cannot park. Each
// mapping is then proven end-to-end (through the cluster's own DNS) in the
// BACKGROUND: a too-old agent image or a competing instance still gets said out
// loud, but the wait for a cluster to schedule the name is not charged to the
// command the user is launching.
// Returns the transport teardown (a no-op when nothing is exposed).
func finishExposes(cfg config, s *exposeSession, run *runConn) (func(), error) {
	// What the projections below record of the workload's files is forgotten
	// with the session.
	stop, err := serveExposes(cfg, s, run)
	if err != nil {
		forgetProjectedFiles()
		return nil, err
	}
	return func() { stop(); forgetProjectedFiles(); removeConfigClones() }, nil
}

// startSession is everything between the tunnel and the command: the stand-ins
// first, which hold the workload's files; its volumes; then the names that no
// stand-in serves and the environment, whose variables name the volumes. The
// returned teardown goes the other way round: a share is unmounted while the
// stand-in that serves it is still there.
//
// run is the connection the run already holds: the mounts and the environment
// are asked for on it (runConn), and only the names are served on a transport
// of their own.
func startSession(cfg config, run *runConn, cmdArgs []string) (func(), error) {
	s, err := openExposes(cfg)
	if err != nil {
		run.close()
		return nil, fmt.Errorf("expose: %w", err)
	}
	stopMounts, err := startMounts(cfg, run)
	if err != nil {
		if s != nil {
			s.teardown()
		}
		run.close()
		return nil, fmt.Errorf("mount: %w", err)
	}
	stopExposes, err := finishExposes(cfg, s, run)
	if err != nil {
		stopMounts()
		run.close()
		return nil, fmt.Errorf("expose: %w", err)
	}
	startSessionLogs(cfg, cmdArgs)
	return func() {
		stopSessionLogs()
		stopMounts()
		stopExposes()
		run.close()
	}, nil
}

// openExposes arms every -s on a transport of its own and puts a stand-in in
// place of each deployed workload that can have one. Nil when there is no -s.
func openExposes(cfg config) (*exposeSession, error) {
	if len(cfg.exposes) == 0 {
		return nil, nil
	}
	tr, err := dialSession(cfg)
	if err != nil {
		return nil, err
	}
	s := &exposeSession{cfg: cfg, tr: tr, groups: map[string][]exposedMapping{}, standins: map[string]*standin{}}
	// Arm every forward first (each -s gets its own sshd-allocated port) and
	// group the mappings by NAME: one signpost carries a name, so a name's
	// ports must reach the agent in one verb (a second one would read as a
	// second SESSION on the name and bounce on the liveness check).
	for _, spec := range cfg.exposes {
		ex, err := tr.Expose(spec)
		if err != nil {
			_, err = s.fail(err)
			return nil, err
		}
		if _, seen := s.groups[spec.Name]; !seen {
			s.order = append(s.order, spec.Name)
		}
		s.groups[spec.Name] = append(s.groups[spec.Name], ex)
	}
	for _, name := range s.order {
		if err := s.standIn(name); err != nil {
			_, err = s.fail(err)
			return nil, err
		}
	}
	return s, nil
}

func serveExposes(cfg config, s *exposeSession, run *runConn) (func(), error) {
	// --env-of: the environment of a workload the session does not park,
	// asked for on the run's connection before anything is served. This is how
	// a -c gets an environment at all, and how a -s borrows another service's
	// rather than the one it replaces; the parked branch below stays out of it.
	if from := cfg.envPolicy.from; from != "" {
		tr, err := run.transport()
		if err != nil {
			if s != nil {
				s.teardown()
			}
			return nil, err
		}
		projectWorkloadEnv(tr, from, cfg.envPolicy, cfg.mountPolicy)
	}
	if s == nil {
		return func() {}, nil
	}
	for _, name := range s.order {
		if s.standins[name] != nil {
			s.projectEnv(name)
			s.prove(s.groups[name])
			continue
		}
		if err := s.provision(name); err != nil {
			return s.fail(err)
		}
		s.prove(s.groups[name])
		// One re-provisioner for the whole name, once its mappings are armed.
		s.armRearm(s.groups[name])
	}
	return s.teardown, nil
}

// exposeSession is one session's -s state: the dedicated transport, what has
// been provisioned on it so far, and the records to forget on the way out.
// startExposes builds it and runs the steps in order; the background checks
// and the re-provisioners keep reading it for the session's lifetime.
type exposeSession struct {
	cfg config
	tr  sessionTransport
	// Set by teardown, read by the background path checks: once the transport is
	// closing, their failures are the session ending, not a verdict on the path.
	done atomic.Bool
	// Names provisioned so far, dropped on teardown AND on any error (a
	// signpost/Service created for spec N must not survive a failure on N or N+1).
	dynamic []string
	// The mappings of each name, by name. The teardown has to tell the agent
	// WHICH session is releasing the name, and that identity is the current
	// agent port of the name's first mapping.
	groups map[string][]exposedMapping
	order  []string // the names, as asked
	// The names a stand-in serves.
	standins map[string]*standin
	// Forgets this session's ~/.plug/served records, the breadcrumb that lets a
	// LATER session name whoever holds a name it is refused.
	unmark []func()
}

// servedAt is what the record says about where this session serves group's
// name, for plug doctor to find it under its profile and check it end to end.
func (s *exposeSession) servedAt(group []exposedMapping) servedAt {
	at := servedAt{cluster: net.JoinHostPort(s.cfg.host, s.cfg.port), profile: s.cfg.profile}
	for _, g := range group {
		at.ports = append(at.ports, servedPort{cluster: g.Spec().ClusterPort, local: g.Spec().LocalPort})
	}
	return at
}

// drop releases every name provisioned so far and forgets their records.
func (s *exposeSession) drop() {
	for _, f := range s.unmark {
		f()
	}
	for _, st := range s.standins {
		st.close()
	}
	for _, name := range s.dynamic {
		// Say it when this fails. Releasing a name is not just removing a
		// signpost: on a takeover it RESTORES what the session parked
		// (containers restarted, service scaled back, k8s Service
		// repointed). The likeliest moment for the Exec to fail is a
		// network already gone, which is exactly when you Ctrl-C, and
		// leaving silently would let you walk away believing a workload
		// came back up when it is still down.
		// Name the port we hold it on. If this name went to another session
		// while we were away (a sleep past the keepalive frees it; the
		// lease only holds while the port answers), the agent must NOT act
		// on our teardown, or we would delete the signpost our successor is
		// now serving and restore a workload it had parked.
		mine := ""
		if g := s.groups[name]; len(g) > 0 {
			mine = " " + g[0].AgentPort()
		}
		out, err := s.tr.Exec("unserve-name " + name + mine)
		var ended *tunnel.ClosedError
		switch {
		case errors.As(err, &ended):
			// The cluster ended the session and restores what it parked
			// itself: there is nothing left to release from here.
			info("%s: released by the cluster, which restores what this session parked", name)
		case out == "ok reassigned":
			info("%s went to another session while this one was running - left alone, "+
				"it belongs to that session now.", name)
		case err != nil:
			info("WARNING could not release %s (%v) - anything this session parked is STILL parked.\n"+
				"      Re-run the session to restore it, or restart the agent (its boot gc restores).", name, err)
		case strings.HasPrefix(out, "error:"):
			info("WARNING releasing %s: %s - anything this session parked is STILL parked.",
				name, strings.TrimSpace(strings.TrimPrefix(out, "error:")))
		}
	}
}

// fail ends the session on err: what was provisioned is dropped, the
// transport closed, and err handed back as startExposes' result.
func (s *exposeSession) fail(err error) (func(), error) {
	s.drop()
	s.tr.Close()
	return nil, err
}

// teardown is what startExposes returns: the session is over.
func (s *exposeSession) teardown() {
	s.done.Store(true)
	// Drop the dynamic names BEFORE the transport goes: a signpost/Service
	// must not outlive its session.
	s.drop()
	s.tr.Close()
}

// serveNameVerb is the verb that provisions a name: ONE per NAME, all its
// cluster ports at once. A service exposing HTTP+SMTP+POP3 on one name is ONE
// signpost listening on all three, each relayed to that mapping's
// sshd-ALLOCATED port (see tunnel/expose.go: allocation is what lets many
// names share one cluster port). takeover: parking a deployed workload owning
// the name is the DEFAULT, restored on exit. The pairs read the groupmates'
// CURRENT AgentPort at call time, so a re-arm that re-allocated one forward's
// port re-provisions the signpost with every port fresh.
func serveNameVerb(group []exposedMapping) string {
	return "serve-name " + group[0].Spec().Name + " " + portPairs(group) + " takeover"
}

// portPairs is <cluster-port>:<agent-port>[,...] as the ports are now.
func portPairs(group []exposedMapping) string {
	pairs := make([]string, 0, len(group))
	for _, g := range group {
		pairs = append(pairs, g.Spec().ClusterPort+":"+g.AgentPort())
	}
	return strings.Join(pairs, ",")
}

// freeOwnHolder offers to stop the session holding name when it is one of
// OURS (same agent port, so it is the holder and not a leftover naming a
// recycled PID). A terminal is required to ask: no prompt in a script or a CI
// job. True when it is gone and the name can be asked for again.
func freeOwnHolder(name, reply string) (bool, error) {
	h := servedHolder(name)
	if !holderIsOurs(h, reply) || !askToStop(h) {
		return false, nil
	}
	if err := stopHolder(h); err != nil {
		return false, fmt.Errorf("%s: could not stop the session holding it: %w", name, err)
	}
	info("%s released - taking it", name)
	return true, nil
}

// standIn has a stand-in take name's place. Nil without one when there is
// nothing to replace or it cannot be: provision serves the name then.
func (s *exposeSession) standIn(name string) error {
	group := s.groups[name]
	st, err := takeStandin(s.tr, name, group, s.cfg.mountPolicy, func(st *standin) (standinReply, []string, error) {
		r, notes, err := st.ask()
		if errors.Is(err, errStandinHeld) {
			freed, ferr := freeOwnHolder(name, err.Error())
			if ferr != nil {
				return r, nil, ferr
			}
			if freed {
				return st.ask()
			}
		}
		return r, notes, err
	})
	var no errStandinUnsupported
	switch {
	case errors.Is(err, errStandinNone):
		return nil
	case errors.As(err, &no):
		info("%s: the deployed workload keeps running beside this session: %s", name, no.why)
		return nil
	case errors.Is(err, errStandinHeld):
		return errors.New(holderVerdict(name, err.Error(), servedHolder(name), s.tr.LocalAddr()))
	case st != nil:
		// In place, and to be undone whatever follows.
		s.dynamic = append(s.dynamic, name)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	s.standins[name] = st
	s.unmark = append(s.unmark, markServed(name, group[0].AgentPort(), os.Args[1:], s.servedAt(group)))
	info("took the place of %s: the deployed workload is stopped for this session (put back on exit)", name)
	st.onAsked = func() { remarkServed(name, group[0].AgentPort(), os.Args[1:], s.servedAt(group)) }
	st.whenLost(func() {
		if s.done.Load() {
			return
		}
		if m, err := s.tr.Exec(serveNameVerb(group)); err != nil || strings.HasPrefix(m, "error:") {
			info("WARNING %s: it could not be served the other way either: %s%v", name, m, err)
			return
		}
		s.armRearm(group)
	})
	st.maintain()
	return nil
}

// projectEnv gives the command the environment of the workload it replaces.
// --env-of named another one: that one was projected already.
func (s *exposeSession) projectEnv(name string) {
	if !s.cfg.envPolicy.off && s.cfg.envPolicy.from == "" {
		projectWorkloadEnv(s.tr, name, s.cfg.envPolicy, s.cfg.mountPolicy)
	}
}

// provision asks the agent for the NAME (a docker signpost, a Swarm service, a
// k8s Service: whatever the deployment has) and registers it for cleanup.
// Provisioning is the whole point of -s: you name a service and it exists,
// with nothing to agree cluster-side beforehand.
func (s *exposeSession) provision(name string) error {
	group := s.groups[name]
	reply, err := s.tr.Exec(serveNameVerb(group))
	if err == nil && strings.Contains(reply, "another live session") {
		freed, ferr := freeOwnHolder(name, reply)
		if ferr != nil {
			return ferr
		}
		if freed {
			reply, err = s.tr.Exec(serveNameVerb(group))
		}
	}
	if err != nil {
		return err
	}
	if strings.HasPrefix(reply, "error:") {
		msg := strings.TrimSpace(strings.TrimPrefix(reply, "error:"))
		// "already exposed by another live session" is correct and unhelpful
		// on its own: the holder is a process you may have no window onto
		// (an editor closed, its terminal panes gone, what ran in them still
		// running). If it is on this machine, we know which one.
		if strings.Contains(msg, "another live session") {
			return errors.New(holderVerdict(name, msg, servedHolder(name), s.tr.LocalAddr()))
		}
		return fmt.Errorf("%s: agent: %s", name, msg)
	}
	// "dynamic" may carry the "parked" note: a deployed workload was parked
	// (stopped / scaled to 0 / repointed) and will be restored on teardown.
	fields := strings.Fields(reply)
	// An agent that created the name answers "dynamic". Anything else is off
	// protocol: an agent that failed says so above, with the access it is
	// missing, so there is nothing to add here beyond refusing to continue.
	if len(fields) == 0 || fields[0] != "dynamic" {
		return fmt.Errorf("%s: agent answered %q, expected \"dynamic\"", name, strings.TrimSpace(reply))
	}
	parked := len(fields) > 1 && fields[1] == "parked"
	split := len(fields) > 2 && fields[2] == "split"
	// Provisioned: register for cleanup BEFORE the check, so a failure
	// later still tears the name down.
	s.dynamic = append(s.dynamic, name)
	s.unmark = append(s.unmark, markServed(name, group[0].AgentPort(), os.Args[1:], s.servedAt(group)))
	if parked {
		info("took over %s - the deployed workload is parked for this session (restored on exit)", name)
		if split {
			// Said at the moment it bites, not left for doctor: a session
			// where every second request reaches the old pod looks like a
			// flaky app, not like a missing RBAC rule.
			info("WARNING %s: HALF of its requests still reach the deployed pod - the agent's RBAC cannot delete", name)
			info("        the EndpointSlice Kubernetes built for it (endpointslices, needed since 2.20.1).")
			info("        Re-apply deploy/plug-k8s.yaml or update the chart that deploys the agent; plug doctor -p <profile> has the one-line patch.")
		}
		// Its environment too, by default: the process that takes a
		// service's place gets the service's variables, secrets included
		// as the pod already had them, the caller's own winning. An agent
		// older than the verb answers "unknown command" and the session
		// runs with the caller's environment alone, as it always did.
		// --env-of named another workload: its environment was projected
		// before the takeover, and the parked one's is not wanted.
		s.projectEnv(name)
	}
	return nil
}

// prove checks each mapping's path: once, briefly, on the caller's time, and
// otherwise in the background.
//
// -s was asked for explicitly: an unproven path must never pass silently
// (fix the cluster side, run again). But proving it is NOT always the
// user's wait to bear. Measured on one Docker Desktop Swarm, the phases
// of a session start are: dial 0.04s, remote bind 0.00s, serve-name 0.03s,
// and then 6s, 37s, 29s on three identical runs, all of it Swarm
// scheduling the signpost task. That wait belongs to the cluster, not to
// the command the user is launching.
//
// The name was created a moment ago, so a probe that fails now means
// "not scheduled yet" far more often than anything else, and the two
// are indistinguishable from the error alone: a freshly created Swarm
// service has no VIP yet, so the cluster answers "Name does not resolve"
// (75ms) word for word as it would for a name that will never exist.
// Branching on that failed every session at startup (one regression's
// worth of learning). So: one short probe, because a cluster that is
// already ready answers in 1-5ms and the session is then proven before
// it starts, and otherwise the wait moves off the critical path.
func (s *exposeSession) prove(group []exposedMapping) {
	for _, ex := range group {
		spec := ex.Spec()
		if verr := ex.Verify(exposeVerifyUpfront); verr == nil {
			info("serving %s (path verified through the cluster)", spec)
			continue
		}
		info("serving %s (proving the path in the background)", spec)
		go func() {
			verr := verifyExposed(ex, spec.Name, s.done.Load)
			// Teardown closes the transport, which fails an in-flight probe.
			// That is the session ending, not a broken path: don't diagnose it.
			if errors.Is(verr, errStopped) || s.done.Load() {
				return
			}
			if verr == nil {
				info("%s: path verified through the cluster", spec.Name)
				return
			}
			info("WARNING %v\n"+
				"      %s is armed but nothing ever reached it. The session keeps running - a name that "+
				"comes up later still works - but as it stands the cluster cannot see this process.\n"+
				"      Check it cluster-side: docker service ps plug-sp-%s / kubectl get svc %s",
				verr, spec.Name, spec.Name, spec.Name)
		}()
	}
}

// armRearm installs the name's re-provisioner. After a reconnect, a restarted
// agent has GC'd the signpost AND, on a takeover, restored the parked
// workload, so the SAME verb is re-run (re-park included) and re-verified:
// the name must not be silently dead (or silently back on the deployed
// version) while the forward reports re-armed.
//
// ONE re-provisioner per NAME, fed by every member's hook. A transport death
// re-arms all of a name's mappings independently, each on a freshly
// allocated port: re-provisioning per member would read the others' ports
// while they are still being reallocated, and rebuild the signpost once per
// member (on Swarm, ~8.5s of delete+recreate each time). So the hooks only
// signal, and this goroutine coalesces the wave: it waits for it to settle,
// then sends ONE serve-name carrying every member's current port.
func (s *exposeSession) armRearm(group []exposedMapping) {
	name := group[0].Spec().Name
	trigger := make(chan struct{}, 1)
	for _, ex := range group {
		ex.OnRearm(func() {
			select {
			case trigger <- struct{}{}:
			default: // a wave is already pending; it will read our port too
			}
		})
	}
	go func() {
		for range trigger {
			// Let the rest of the wave land, then drain what it queued: the
			// verb below reads every member's port at call time, so one pass
			// covers them all.
			time.Sleep(rearmSettle)
			select {
			case <-trigger:
			default:
			}
			if s.done.Load() {
				return
			}
			m, err := s.tr.Exec(serveNameVerb(group))
			switch {
			case err != nil:
				info("WARNING %s: re-provisioning after reconnect failed (%v) - the name may be unreachable", name, err)
				continue
			case strings.HasPrefix(m, "error:"):
				info("WARNING %s: agent refused to re-provision after reconnect: %s", name, strings.TrimSpace(strings.TrimPrefix(m, "error:")))
				continue
			}
			remarkServed(name, group[0].AgentPort(), os.Args[1:], s.servedAt(group))
			// Same race as at startup, and worse to get wrong here: the verb
			// above just re-created the signpost, so a single early probe
			// would time out and report the name dead while it was merely
			// coming up: a scary note about a path that then works.
			if verr := verifyExposed(group[0], name, s.done.Load); verr != nil {
				if !errors.Is(verr, errStopped) && !s.done.Load() {
					info("WARNING %s: re-provisioned after reconnect but nothing reached it (%v)", name, verr)
				}
				continue
			}
			info("%s: re-provisioned and verified after reconnect", name)
		}
	}()
}

// isLoopback reports whether host is the local machine (no network to intercept).
func isLoopback(host string) bool {
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// runCoreInProcess is the autonomous datapath: this process dials its own tunnel
// and holds it for the child's lifetime.
//
// It existed twice, as coreRun on Linux and coreRunInProcess on Windows, the same
// twenty lines under two names. Windows chooses between the service model and
// this one at runtime, Linux only ever has this one, and neither difference is in
// the body. Having it once means a fix to the teardown order, or to what is said
// when the tunnel will not open, lands on both rather than on whichever file the
// person had open.
func runCoreInProcess(cfg config, cmdArgs []string) int {
	tr, err := dialTunnel(cfg)
	if err != nil {
		info("connect: %v", err)
		return 1
	}
	defer tr.Close()

	// Before the child exists: on Linux it clones its mount namespace from
	// this one (tun.Run's shim), so what is mounted here is what it sees.
	stop, err := startSession(cfg, &runConn{cfg: cfg, held: tunnelSession{tr}}, cmdArgs)
	if err != nil {
		info("%v", err)
		return 1
	}
	defer stop()

	info("tunnel ready - running your command")
	// After the projections, which brought the files the arguments may name.
	code, rerr := tun.Run(tr, repointSessionArgs(cfg, cmdArgs), info)
	if rerr != nil {
		info("%v", rerr)
	}
	return code
}

// projectWorkloadEnv asks the agent for the parked workload's environment and
// sets what the merge rule keeps on this process, so the command inherits it.
// The agent's stderr notes (a missing right, keys that came through empty) are
// relayed as info lines: they explain, they do not fail the session.
func projectWorkloadEnv(tr envExecer, name string, p envPolicy, mp mountPolicy) {
	reply, err := readWorkloadEnv(tr, name)
	if err != nil {
		info("%s: could not read the deployed workload's environment (%v); your own applies", name, err)
		return
	}
	if reply.agentErr != "" {
		// An agent older than the verb says "unknown command" (handled by the
		// fallback in readWorkloadEnv); a newer one says what it could not read.
		// Either way the session says it, once: three takeovers on a CI leg
		// answered nothing at all here and the cause was invisible for an evening.
		info("%s: the agent did not hand over the environment: %s", name, reply.agentErr)
		return
	}
	for _, n := range reply.notes {
		info("%s: %s", name, n) // the agent explaining itself
	}
	// What the variables name, as the pod has it: the arguments' check of what
	// nothing names (sayUnnamedPaths) reads it once they are repointed.
	recordEnvPaths(name, reply.vars)
	// The mounted secret/configMap files too (a CA in PEM, a keystore): served
	// live by the workload's share the session mounted; the variables that name
	// their cluster path are repointed there so they resolve locally. A miss
	// here does not fail the session - the variables come through either way,
	// they just may point at a path that is not on this machine.
	vars := reply.vars
	if line := mp.said(name); line != "" {
		info("%s", line)
	}
	if mp.off {
		// --no-mount: nothing the workload mounts is brought over; the
		// variables keep the pod's paths.
	} else if sh, ok := workloadShareOf(name); ok {
		// Served live by the workload's share, mounted by startMounts: the
		// variables point into the mount.
		if len(sh.files) > 0 {
			var missing []string
			vars, missing = localizeFileEnv(vars, sh.files, sh.root)
			// The arguments follow them: only when the
			// environment is projected, so --no-env hands over nothing.
			recordLiveFiles(name, sh.root, sh.files)
			info("%s: %d mounted file path(s) served live under %s and repointed", name, len(sh.files), sh.root)
			for _, k := range missing {
				info("%s: %s keeps the pod's path: the file it names is not in the share", name, k)
			}
		}
	}
	// And its data VOLUMES, mounted live by startMounts before this ran
	// (option B, the same shape): the variables naming a volume's cluster
	// path now name the mount.
	if mounts := autoMountsFor(name); len(mounts) > 0 {
		vars = localizeVolumeEnv(vars, mounts)
		var where []string
		for _, m := range mounts {
			where = append(where, m.cluster+" → "+m.local)
		}
		info("%s: %d volume(s) mounted live and repointed: %s", name, len(mounts), strings.Join(where, ", "))
	}
	// What --no-mount=/a,/b left out keeps the pod's path, even where it sits
	// inside a mount that was brought (a file of a served Secret).
	for i, kv := range reply.vars {
		if _, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(v, "/") && mp.leaves(v) {
			vars[i] = kv
		}
	}
	set, kept, empty := mergeWorkloadEnvWithEmpty(vars, os.Environ(), p)
	applyWorkloadEnv(set)
	if len(set) == 0 && len(kept) == 0 {
		// Not silence. An empty answer with no note is an agent that found
		// nothing to read, and a person (or a CI log) must be able to tell
		// that from a verb that was never asked.
		info("%s: the agent handed over no environment for the deployed workload; your own applies", name)
		return
	}
	line := fmt.Sprintf("%s: %d variable(s) from the deployed workload given to your command", name, len(set))
	if len(kept) > 0 {
		line += "; yours kept for " + strings.Join(kept, ", ")
	}
	if len(empty) > 0 {
		line += fmt.Sprintf("; %d arrived EMPTY (%s), see the note above", len(empty), strings.Join(empty, ", "))
	}
	info("%s", line)
}
