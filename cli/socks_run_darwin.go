//go:build darwin

package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/softwarity/plug/cli/internal/tun"
)

// coreRun on macOS: the datapath is held by ONE persistent GLOBAL daemon that
// serves every cluster (macOS repoints DNS machine-wide, so a per-cluster daemon
// can't coexist). A `plug -p X <cmd>` opens NO tunnel of its own - it registers as
// a client of cluster X (the marker carries X's key), makes sure the daemon is up,
// waits for the daemon to have opened X's tunnel, then runs the child. The child's
// flows are attributed back to X by PID at connect. Restart your processes freely:
// the daemon (and every tunnel) survives them.
func coreRun(cfg config, cmdArgs []string) int {
	self := launchedBinary(os.Getenv("PLUG_CORE") == "1", os.Executable)
	if msg := datapathRefusal(os.Geteuid(), self, func() bool { return tun.DaemonAlive(globalKey) }); msg != "" {
		info("%s", msg)
		return 1
	}
	key := cfg.host + ":" + cfg.port
	// One cluster, one account. Registering is what makes a process a member of a
	// cluster, and it happens before anything authenticates, so this is the moment
	// to refuse: see tun.ClusterHeldByOther. Asked and registered in one step
	// (RegisterClientExclusive), so two accounts launched together cannot both
	// find it free.
	//
	// Register FIRST (the marker carries our cluster key) so the daemon's reconcile
	// always sees us, and opens our cluster's tunnel, before we run.
	unregister, other, held := tun.RegisterClientExclusive(key, os.Getpid(), cfg.key, tun.ThisAccount())
	if held {
		info(tun.ClusterHeldRefusal, key, other)
		return 1
	}
	defer unregister()

	awaitStoppedDaemon(tun.DaemonStopping, daemonStopWait)
	if !tun.DaemonAlive(globalKey) {
		// Two `plug` launched at once both try to start the daemon; only one wins
		// the leader flock. If OUR attempt fails but a daemon is now up (the other
		// won), that's fine - proceed to wait for our cluster's tunnel.
		if err := startDaemonDetached(cfg); err != nil && !tun.DaemonAlive(globalKey) {
			info("cannot start the plug daemon: %v", err)
			return 1
		}
	}
	waitClusterReady(key)
	// The daemon's tunnel is shared and belongs to no run: this one holds its
	// own connection, which is its session on the agent (session_end.go).
	run, stopSession, err := holdSession(cfg)
	if err != nil {
		info("connect: %v", err)
		return 1
	}
	defer stopSession()
	// The reverse direction is per-session, not per-cluster: it rides its own
	// transport in THIS process, not the shared daemon - Ctrl-C closes the port.
	stop, err := startSession(cfg, run, cmdArgs)
	if err != nil {
		info("%v", err)
		return 1
	}
	defer stop()
	// After the projections, which brought the files the arguments may name.
	return runChildEnv(repointSessionArgs(cfg, cmdArgs), goResolverEnv())
}

// datapathRefusal is what a plug without root's privilege says in place of a
// session, and "" for one that holds it.
//
// Everything a session goes through here is root's: the daemon that holds the
// datapath, its lock, and the registry a run joins it by. The installed plug is
// setuid root; one that was built, or copied out of its place, is not, and can
// neither start that daemon nor join the one that runs. It used to try anyway
// and to print the line some daemon's log ended on. self is the binary, named
// because the plug that answers is then not the one on the PATH. alive is
// asked only of a plug that is refused.
func datapathRefusal(euid int, self string, alive func() bool) string {
	if euid == 0 {
		return ""
	}
	const remedy = "\n      Run the installed plug, or re-run the install one-liner (it grants the privilege once)"
	if alive() {
		return fmt.Sprintf("a plug daemon is running, and %s cannot join it without root's privilege (the installed plug is setuid root).", self) + remedy
	}
	return fmt.Sprintf("%s cannot start the plug daemon without root's privilege (the installed plug is setuid root).", self) + remedy
}

// launchedBinary names the plug that lacks the privilege, for datapathRefusal:
// the binary this process runs, unless it is a core a launcher took out of the
// store. That one is never setuid itself, it runs with what its launcher
// holds, and naming it would send the reader to the store.
func launchedBinary(core bool, executable func() (string, error)) string {
	if !core {
		if p, err := executable(); err == nil {
			return p
		}
	}
	return "the plug you ran"
}

// goResolverEnv is the child environment with GODEBUG=netdns=go appended. macOS
// only: on a network without a usable default resolver, getaddrinfo stalls a
// flat ~5s per single-label lookup (mDNSResponder tries .local before the search
// domain - measured 5.02s while plug's own DNS answered in 20ms), which killed
// every Go client with a 5s timeout. Go's PURE resolver reads the
// /etc/resolv.conf plug writes and answered in ~0.2s in the same session - so
// put Go children on that proven path. Non-Go children ignore GODEBUG entirely;
// an explicit user netdns choice is preserved.
func goResolverEnv() []string {
	env := os.Environ()
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GODEBUG="); ok {
			if strings.Contains(v, "netdns=") {
				return env // the user already chose a resolver - keep it
			}
			env[i] = kv + ",netdns=go"
			return env
		}
	}
	return append(env, "GODEBUG=netdns=go")
}
