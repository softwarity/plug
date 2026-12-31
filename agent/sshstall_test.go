package agent

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// A client that asks for a long answer and reads none of it used to keep the
// verb's process, and the place it holds, for as long as it kept the
// connection. The verb is ended once one of its writes has waited for the
// grace; a client that reads slowly is not concerned.
func TestAVerbNobodyReadsIsEnded(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	const size = 8 << 20
	g := startGated(t, func(s *sshServer) {
		s.stall = 300 * time.Millisecond
		tunnel := s.execFor
		s.execFor = func(user string) []string {
			if user == downloadUser {
				return []string{"/bin/sh", "-c", "echo $$ > " + pidFile + "; exec head -c " + strconv.Itoa(size) + " /dev/zero"}
			}
			return tunnel(user)
		}
	})
	start := func() (*ssh.Session, io.Reader) {
		t.Helper()
		_ = os.Remove(pidFile)
		cl, err := dial(t, g.addr, downloadUser)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cl.Close() })
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		out, err := sess.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Start("install"); err != nil {
			t.Fatal(err)
		}
		return sess, out
	}
	verbPid := func() int {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if b, err := os.ReadFile(pidFile); err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					return pid
				}
			}
		}
		t.Fatal("the verb never started")
		return 0
	}

	// Reads nothing: the window fills, the verb's write waits, the verb goes.
	_, _ = start()
	pid := verbPid()
	gone := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !gone; time.Sleep(20 * time.Millisecond) {
		gone = syscall.Kill(pid, 0) != nil
	}
	if !gone {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the verb (pid %d) is still running, its output unread for well over the grace", pid)
	}

	// Reads slowly, and reads: every byte arrives, however long the whole takes.
	sess, out := start()
	var wg sync.WaitGroup
	got := 0
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 64<<10)
		for {
			n, err := out.Read(buf)
			got += n
			if err != nil {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	if err := sess.Wait(); err != nil {
		t.Errorf("a verb read slowly ended with %v", err)
	}
	wg.Wait()
	if got != size {
		t.Errorf("a slow reader received %d bytes of %d", got, size)
	}
}

// A verb that finishes after its connection's teardown has nothing to announce:
// the names of that connection were withdrawn already, and a Served sent then
// would stay on the Host's screen with no teardown left to take it back.
func TestNothingIsAnnouncedForAConnectionThatIsOver(t *testing.T) {
	h := &servedHost{served: make(chan NameEvent, 4)}
	s := &sshServer{host: h, logf: func(string, ...any) {}}

	live := &forwardSet{srv: s}
	s.announce(live, "alice", "serve-name orders 8080:41000 takeover", "dynamic")
	select {
	case e := <-h.served:
		if e.Name != "orders" || e.Who != "alice" {
			t.Errorf("announced %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a name served on a live connection was not announced")
	}
	if names := live.takeAll(); len(names) != 1 || names[0] != "orders" {
		t.Errorf("the teardown withdraws %v, want the name that was announced", names)
	}

	over := &forwardSet{srv: s}
	over.takeAll() // its teardown has passed
	s.announce(over, "alice", "serve-name billing 8080:41001 takeover", "dynamic")
	select {
	case e := <-h.served:
		t.Errorf("announced %q for a connection that is over", e.Name)
	case <-time.After(300 * time.Millisecond):
	}
	if names := over.takeAll(); len(names) != 0 {
		t.Errorf("a connection that is over holds %v again", names)
	}
}

type servedHost struct{ served chan NameEvent }

func (h *servedHost) HostKey() (ssh.Signer, error)        { return nil, nil }
func (h *servedHost) Verify(ssh.PublicKey) (string, bool) { return "", false }
func (h *servedHost) Served(e NameEvent)                  { h.served <- e }
func (h *servedHost) Unserved(string)                     {}

// The stand-in keeps the end of its file server's log, not all of it.
func TestTheTailKeepsTheEndAndNoMore(t *testing.T) {
	tw := &tailWriter{max: 16}
	for i := range 100 {
		_, _ = tw.Write([]byte("line " + strconv.Itoa(i) + "\n"))
	}
	if got := tw.String(); len(got) > 16 || !strings.HasSuffix(got, "line 99\n") {
		t.Errorf("kept %q, want at most 16 bytes ending with the last line", got)
	}
}
