package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countingDials hands f to every dialSession and counts them.
func countingDials(t *testing.T, f *fakeSession) *atomic.Int32 {
	t.Helper()
	saved := dialSession
	t.Cleanup(func() { dialSession = saved })
	n := &atomic.Int32{}
	dialSession = func(config) (sessionTransport, error) { n.Add(1); return f, nil }
	return n
}

// The connection a run asks its questions on: the one it holds, never closed
// from here, or one opened at the first question and closed once.
func TestTheQuestionsOfARunShareOneConnection(t *testing.T) {
	t.Run("a run that holds none opens one, once, and closes it", func(t *testing.T) {
		f := newFakeSession(nil)
		dials := countingDials(t, f)
		run := &runConn{cfg: config{host: "agent.example", port: "2222"}}
		first, err := run.transport()
		if err != nil {
			t.Fatal(err)
		}
		second, _ := run.transport()
		if first != second || dials.Load() != 1 {
			t.Errorf("%d dial(s) for two questions, want one connection", dials.Load())
		}
		run.close()
		run.close()
		if n := f.closedTimes(); n != 1 {
			t.Errorf("closed %d time(s), want once", n)
		}
		// Asked again after the close, it opens another: nothing is left dangling.
		if _, err := run.transport(); err != nil || dials.Load() != 2 {
			t.Errorf("after a close, %d dial(s) and %v", dials.Load(), err)
		}
		run.close()
	})
	t.Run("a run that holds one is asked on it, and it is never closed here", func(t *testing.T) {
		held := newFakeSession(nil)
		dials := countingDials(t, newFakeSession(nil))
		run := &runConn{cfg: config{host: "agent.example", port: "2222"}, held: held}
		tr, err := run.transport()
		if err != nil || tr != sessionTransport(held) {
			t.Fatalf("asked on %v (%v), want the held connection", tr, err)
		}
		run.close()
		if dials.Load() != 0 || held.closedTimes() != 0 {
			t.Errorf("%d dial(s), held closed %d time(s): the run's own connection is the run's to close", dials.Load(), held.closedTimes())
		}
	})
}

// A --dockerrun's sidecar holds the datapath and runs nothing that would read
// a volume: it mounts nothing and asks nothing, so it opens no connection for
// it, whatever names it serves.
func TestASidecarMountsNothingAndDialsNothing(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	smb := installFakeSMB(t)
	f := fakeMountSession(shareAgent)
	dials := countingDials(t, f)
	cfg := config{host: "agent.example", port: "2222", sidecar: true, exposes: exposeSpecs("geo:80:3000"), envPolicy: envPolicy{from: "geo"}}
	stop, err := startMounts(cfg, &runConn{cfg: cfg})
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if dials.Load() != 0 || len(f.verbs()) != 0 || len(smb.at) != 0 {
		t.Errorf("a sidecar dialled %d time(s), asked %v and mounted %v", dials.Load(), f.verbs(), smb.at)
	}
}

// A --dockerrun asks for the workload's environment and for what it mounts on
// ONE connection, which is this process's own. With nothing served to the
// container it is closed before the container starts, as each question closed
// its own before: held idle, its keepalive would talk in the session for as
// long as the container lives. With a share served, it carries the share's
// liveness and stays until the container is gone.
func TestADockerRunAsksOnOneConnectionAndClosesItWhenItHoldsNothing(t *testing.T) {
	for _, c := range []struct {
		name       string
		agent      func(string) (string, error)
		heldDuring int // closes seen while the container runs
	}{
		{"nothing to serve the container", func(cmd string) (string, error) {
			switch {
			case strings.HasPrefix(cmd, "env-ofz geo"):
				return "GEO_REGION=eu\x00", nil
			case strings.HasPrefix(cmd, "mount-workload geo "):
				return "none", nil
			}
			return mountAgent(cmd)
		}, 1},
		{"a share served to the container", func(cmd string) (string, error) {
			if strings.HasPrefix(cmd, "env-ofz geo") {
				return "GEO_REGION=eu\x00", nil
			}
			return shareAgent(cmd)
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			sandboxHome(t)
			sandboxTemp(t)
			installFakeSMB(t)
			installFakeDocker(t)
			t.Setenv("PLUG_DOCKER_IMAGE", "softwarity/plug:test")
			t.Setenv("PLUG_DOCKER_NETWORK", "")
			hold := filepath.Join(t.TempDir(), "hold")
			t.Setenv(fakeDockerHoldEnv, hold)
			savedMounts, savedShares := dockerMounts, dockerShares
			dockerMounts, dockerShares = nil, nil
			t.Cleanup(func() { dockerMounts, dockerShares = savedMounts, savedShares })

			f := fakeMountSession(c.agent)
			dials := countingDials(t, f)
			key := filepath.Join(t.TempDir(), "prod.key")
			if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := config{host: "h.example", port: "2200", key: key, dockerRun: true, envPolicy: envPolicy{from: "geo"}}

			done := make(chan int, 1)
			go func() { done <- runDockerRun(cfg, []string{"docker", "run", "--rm", "busybox", "true"}, nil, true) }()
			deadline := time.Now().Add(3 * time.Minute) // each docker call is this test binary starting again
			for time.Now().Before(deadline) {
				if _, err := os.Stat(hold + ".started"); err == nil {
					break
				}
				select {
				case code := <-done:
					t.Fatalf("the run ended (%d) before its container started; asked %v", code, f.verbs())
				case <-time.After(20 * time.Millisecond):
				}
			}
			if _, err := os.Stat(hold + ".started"); err != nil {
				t.Fatal("the container never started")
			}
			if dials.Load() != 1 {
				t.Errorf("%d connection(s) opened for the environment and the mounts, want one", dials.Load())
			}
			if n := f.closedTimes(); n != c.heldDuring {
				t.Errorf("while the container runs the connection was closed %d time(s), want %d; asked %v", n, c.heldDuring, f.verbs())
			}
			if err := os.WriteFile(hold, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Minute):
				t.Fatal("the run did not end once its container had")
			}
			if n := f.closedTimes(); n != 1 {
				t.Errorf("closed %d time(s) over the whole run, want once", n)
			}
			if dials.Load() != 1 {
				t.Errorf("%d connection(s) over the whole run, want one", dials.Load())
			}
			if got := f.askedPrefixed("env-ofz geo"); len(got) != 1 {
				t.Errorf("the environment was asked for %d time(s): %v", len(got), f.verbs())
			}
			if rel := f.released(); len(rel) != 1 || rel[0] != 1 {
				t.Errorf("the liveness forward was let go of as %v, want once", rel)
			}
		})
	}
}
