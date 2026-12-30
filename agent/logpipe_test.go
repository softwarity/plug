package agent

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

// An agent whose log nobody reads any more. Its stderr is a pipe the container
// runtime reads, and Go ends a program that writes to a broken pipe on its
// stdout or stderr without a word: the agent was gone at its next log line,
// the request it was answering cut in the middle (a member revoking a key read
// "EOF" with the roster already written), every other session with it, and
// two "ready" in a row in its log with nothing between them.
//
// Driven on a process of its own, the agent's real entry point given a command
// line it refuses: the refusal is a line on stderr, then exit status 1. With
// the reader gone, the status must still be the refusal's, not a signal's.
func TestTheAgentOutlivesTheReaderOfItsLog(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), mainAsEnv+"=signpost")
	cmd.Stderr = w
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Nobody reads its log from here on, and only then is it let go.
	w.Close()
	r.Close()
	in.Close()
	err = cmd.Wait()
	var ended *exec.ExitError
	if !errors.As(err, &ended) {
		t.Fatalf("an agent given a command line it refuses ended with %v, want exit status 1", err)
	}
	if ws, ok := ended.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		t.Fatalf("the agent died of %v at its first log line once nobody read its log", ws.Signal())
	}
	if ended.ExitCode() != 1 {
		t.Errorf("exit status %d, want the refusal's 1", ended.ExitCode())
	}
}
