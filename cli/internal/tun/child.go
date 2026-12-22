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

// waitChild starts child on our stdio, relays a targeted SIGTERM to it, waits
// for it and returns its exit code: 127 when it could not start, the child's
// own code when it ran, 1 with the error for anything else. The per-OS
// runChild builds the command (a mount-namespace re-exec on Linux, the bare
// command elsewhere); what happens once it exists is the same everywhere.
func waitChild(child *exec.Cmd) (int, error) {
	child.Stdin = os.Stdin
	WireOutput(child)

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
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
			// without restoring the tty. Only a targeted SIGTERM is relayed.
			if s == syscall.SIGTERM {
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
