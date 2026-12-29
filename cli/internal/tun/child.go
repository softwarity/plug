package tun

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// Stdout and Stderr are where the command's output goes. The terminal, unless
// the session copies it elsewhere too (a stand-in's log): the command then
// writes to a pipe, as it does in a container.
var Stdout, Stderr io.Writer = os.Stdout, os.Stderr

// outputGrace is how long a command that has exited may leave its pipes open:
// something it started in the background may hold them for ever.
const outputGrace = 2 * time.Second

// WireOutput gives child the session's output.
func WireOutput(child *exec.Cmd) {
	child.Stdout, child.Stderr = Stdout, Stderr
	child.WaitDelay = outputGrace
}

// SessionSignals are the signals plug outlives while a command runs, so that a
// session is ended and not abandoned: Ctrl-C, a targeted SIGTERM, and the
// SIGHUP of a terminal that closes.
//
// SIGHUP was left to its default, which ends the process on the spot: closing
// a terminal tab skipped the whole teardown, and what the session held stayed
// held (a mount whose server is gone, the record of a served name, the
// resolver on macOS until the daemon noticed). It is passed on to the command,
// as SIGTERM is (relayed), and the session is closed once the command has
// ended: a SIGHUP sent to plug alone used to end plug, and must still end the
// session. A terminal that closes signals the whole foreground group, so the
// command may hear it twice, which costs nothing: unlike a second Ctrl-C, a
// second hangup asks for nothing more than the first.
//
// Not under nohup. A process started with SIGHUP ignored is asking to outlive
// its terminal, and catching the signal here would also hand the command the
// default action in place of the ignore it was meant to inherit.
func SessionSignals() []os.Signal {
	s := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		s = append(s, syscall.SIGHUP)
	}
	return s
}

// relayed says s is a signal plug passes on to the command it runs: a request
// to stop, or a hangup. Never SIGINT, which the terminal already gave it.
func relayed(s os.Signal) bool { return s == syscall.SIGTERM || s == syscall.SIGHUP }

// Relayed is relayed, for the loops the CLI keeps outside this package.
func Relayed(s os.Signal) bool { return relayed(s) }

// CommandEnviron is the environment the person's command is given: env (nil
// for this process's own) without PLUG_CORE, the switch that makes this binary
// run as a core. Inherited, it made every plug started INSIDE a session a core
// with no cluster to serve: a plug doctor typed in a shell opened by plug -c
// answered with a core's usage error.
func CommandEnviron(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if kv == "PLUG_CORE=1" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// waitChild starts child on our stdio, relays a targeted SIGTERM to it, waits
// for it and returns its exit code: 127 when it could not start, the child's
// own code when it ran, 1 with the error for anything else. The per-OS
// runChild builds the command (a mount-namespace re-exec on Linux, the bare
// command elsewhere); what happens once it exists is the same everywhere.
func waitChild(child *exec.Cmd) (int, error) {
	child.Stdin = os.Stdin
	WireOutput(child)

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, SessionSignals()...)
	defer signal.Stop(sigs)

	if err := child.Start(); err != nil {
		return 127, err
	}
	exited, stop := make(chan struct{}), StopRequested()
	defer close(exited)
	go func() {
		select {
		case <-stop:
			Terminate(child.Process)
		case <-exited:
		}
	}()
	go func() {
		for s := range sigs {
			// Ctrl-C (SIGINT) is group-delivered: the child already has it;
			// re-sending doubled it and dev servers force-quit on the second
			// without restoring the tty. A SIGTERM or a hangup is relayed.
			if relayed(s) {
				_ = child.Process.Signal(s)
			}
		}
	}()

	err := child.Wait()
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	return 1, err
}
