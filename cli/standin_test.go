package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/softwarity/plug/cli/internal/tun"
)

// fakeStandin is the cluster side: the verb's answers, and a control port.
type fakeStandin struct {
	*fakeSession
	mu     sync.Mutex
	answer string // the stand-in verb's
	hellos []map[string]any
	conns  []net.Conn
	out    [2]strings.Builder
}

func newFakeStandin(t *testing.T, answer string) *fakeStandin {
	t.Helper()
	f := &fakeStandin{answer: answer}
	f.fakeSession = newFakeSession(func(cmd string) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case strings.HasPrefix(cmd, "stand-in "):
			return f.answer, nil
		case strings.HasPrefix(cmd, "mount-workload "):
			return "none", nil
		case strings.HasPrefix(cmd, "serve-name "):
			return "dynamic parked", nil
		case strings.HasPrefix(cmd, "unserve-name "):
			return "ok", nil
		case strings.HasPrefix(cmd, "env-ofz "):
			return "GREETING=hi", nil
		}
		return "error: unknown command", nil
	})
	f.dial = func(addr string) (net.Conn, error) {
		if !strings.HasSuffix(addr, ":14450") {
			return nil, errors.New("nothing there")
		}
		a, b := net.Pipe()
		f.mu.Lock()
		f.conns = append(f.conns, b)
		f.mu.Unlock()
		go f.serve(b)
		return a, nil
	}
	installFakeSession(t, f.fakeSession)
	wasRetry, wasSettle := standinRetry, rearmSettle
	standinRetry, rearmSettle = 5*time.Millisecond, time.Millisecond
	t.Cleanup(func() { standinRetry, rearmSettle = wasRetry, wasSettle })
	return f
}

func (f *fakeStandin) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var h map[string]any
	_ = json.Unmarshal(line, &h)
	f.mu.Lock()
	f.hellos = append(f.hellos, h)
	f.mu.Unlock()
	if _, err := io.WriteString(c, "ok\n"); err != nil {
		return
	}
	var head [5]byte
	for {
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return
		}
		b := make([]byte, binary.BigEndian.Uint32(head[1:]))
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		f.mu.Lock()
		f.out[head[0]-1].Write(b)
		f.mu.Unlock()
	}
}

func (f *fakeStandin) count(prefix string) int {
	f.fakeSession.mu.Lock()
	defer f.fakeSession.mu.Unlock()
	n := 0
	for _, a := range f.asked {
		if strings.HasPrefix(a, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeStandin) said(stream int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out[stream-1].String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("never: " + what)
}

// The core's own command line ends with the hold's: it is not the hold, and a
// sidecar taken for ready on it had no tunnel and no stand-in yet.
func TestSidecarHolds(t *testing.T) {
	core := "root 1 0 0 10:00 ? 00:00:00 /opt/plug/bin/plug-linux-arm64 -s web:80:80 /opt/plug/bin/plug-linux-arm64 __plug-hold\n"
	hold := "root 9 1 0 10:00 ? 00:00:00 /opt/plug/bin/plug-linux-arm64 __plug-hold\n"
	if head := "UID PID PPID C STIME TTY TIME CMD\n"; sidecarHolds(head+core) || !sidecarHolds(head+core+hold) || sidecarHolds("") {
		t.Error("the hold is the process that is nothing but it")
	}
}

const standinAnswer = "# a note\nstand-in workload=deployment/geo port=14450 share=plug share-host=plug-mnt-geo-1 share-port=445 allow=10.0.0.1 host=10.0.0.7 relay=3000=10.0.0.1:40001"

func TestParseStandinReply(t *testing.T) {
	r, notes, err := parseStandinReply(standinAnswer + " host=10.0.0.8 file=/etc/tls volume=/data")
	if err != nil || len(notes) != 1 || len(r.hosts) != 2 || r.relays["3000"] != "10.0.0.1:40001" ||
		r.shareHost != "plug-mnt-geo-1" || r.files[0] != "/etc/tls" || r.volumes[0] != "/data" {
		t.Errorf("%+v %v %v", r, notes, err)
	}
	var no errStandinUnsupported
	if _, _, err := parseStandinReply("error: unsupported: a bare pod"); !errors.As(err, &no) || no.why != "a bare pod" {
		t.Errorf("unsupported: %v", err)
	}
	for _, s := range []string{"error: none: no Service", "error: unknown command"} {
		if _, _, err := parseStandinReply(s); !errors.Is(err, errStandinNone) {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"", "dynamic", "stand-in port=1", "error: broken"} {
		if _, _, err := parseStandinReply(s); err == nil || errors.Is(err, errStandinNone) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

// The whole of it: the workload replaced, its environment read, the output
// copied to its log, the last line included, and the name given back.
func TestSessionThroughAStandin(t *testing.T) {
	sandboxHome(t)
	f := newFakeStandin(t, standinAnswer)
	stop, err := startSession(config{exposes: exposeSpecs("geo:80:3000")}, &runConn{}, []string{"app"})
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("GREETING") != "hi" {
		t.Error("the workload's environment did not come")
	}
	os.Unsetenv("GREETING")
	if n := f.count("serve-name"); n != 0 {
		t.Errorf("the Service was repointed too (%d)", n)
	}
	io.WriteString(tun.Stdout, "audit: ok\n")
	if _, err := io.WriteString(tun.Stderr, "a warning\n"); err != nil {
		t.Log("the test's own stderr:", err)
	}
	io.WriteString(tun.Stdout, "last\n")
	stop()
	if got := f.said(1); got != "audit: ok\nlast\n" {
		t.Errorf("stdout there: %q", got)
	}
	if got := f.said(2); got != "a warning\n" {
		t.Errorf("stderr there: %q", got)
	}
	if f.count("unserve-name geo ") != 1 || standinOf("geo") != nil || tun.Stdout != io.Writer(os.Stdout) {
		t.Error("the session left something behind")
	}
	h := f.hellos[0]
	if h["token"] == "" || h["relays"].(map[string]any)["3000"] != "10.0.0.1:40001" || h["user"] != nil {
		t.Errorf("hello: %v", h)
	}
}

// The pod is replaced in the middle: the session finds the new one, tells it,
// and what the command wrote in between is not lost.
func TestStandinPodReplaced(t *testing.T) {
	sandboxHome(t)
	f := newFakeStandin(t, standinAnswer)
	stop, err := startSession(config{exposes: exposeSpecs("geo:80:3000"), envPolicy: envPolicy{off: true}}, &runConn{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	f.mu.Lock()
	f.answer = strings.ReplaceAll(standinAnswer, "10.0.0.7", "10.0.0.9")
	old := f.conns[0]
	f.mu.Unlock()
	old.Close()
	io.WriteString(tun.Stdout, "while away\n")
	eventually(t, "the line reaches the new pod", func() bool { return f.said(1) == "while away\n" })
	if n := f.count("stand-in "); n != 2 {
		t.Errorf("asked %d times", n)
	}
}

// A reconnection to the agent: new ports, the same stand-in, told again.
func TestStandinAfterAReconnection(t *testing.T) {
	sandboxHome(t)
	f := newFakeStandin(t, standinAnswer)
	stop, err := startSession(config{exposes: exposeSpecs("geo:80:3000"), envPolicy: envPolicy{off: true}}, &runConn{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	f.exposed[0].reconnect("40077")
	eventually(t, "the stand-in is told the new port", func() bool { return f.count("stand-in geo 80:40077 ") == 1 })
	eventually(t, "it is said hello to again", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.hellos) == 2 })
	// And the session's record names the port the name is now held on. Waited
	// for: the session writes it once the stand-in was asked again, and a test
	// that left before that had its home removed under a file being written
	// ("directory not empty", once in a run of the whole package).
	eventually(t, "the session's record names the new port", func() bool {
		h := servedHolder("geo")
		return h != nil && h.port == "40077"
	})
}

// The cluster takes the workload back: the name is served the other way and
// the stand-in is not asked for again.
func TestStandinTakenBack(t *testing.T) {
	sandboxHome(t)
	f := newFakeStandin(t, standinAnswer)
	stop, err := startSession(config{exposes: exposeSpecs("geo:80:3000"), envPolicy: envPolicy{off: true}}, &runConn{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	f.mu.Lock()
	f.answer = "error: unsupported: put back by Argo CD"
	old := f.conns[0]
	f.mu.Unlock()
	old.Close()
	eventually(t, "the name is served the other way", func() bool { return f.count("serve-name geo ") == 1 })
	if standinOf("geo") != nil {
		t.Error("still held as a stand-in")
	}
}

func TestStandinRefusals(t *testing.T) {
	sandboxHome(t)
	for answer, want := range map[string]struct {
		served int
		fails  bool
	}{
		"error: none: no Service":        {served: 1},
		"error: unsupported: a bare pod": {served: 1},
		"error: the stand-in for the deployment geo did not start, and the workload is being put back: ErrImagePull": {fails: true},
	} {
		f := newFakeStandin(t, answer)
		stop, err := startSession(config{exposes: exposeSpecs("geo:80:3000"), envPolicy: envPolicy{off: true}}, &runConn{}, nil)
		if (err != nil) != want.fails || f.count("serve-name") != want.served {
			t.Errorf("%q: %v, served %d", answer, err, f.count("serve-name"))
		}
		if err == nil {
			stop()
		}
	}
}

// A stand-in out of reach never holds the command back, and what it cannot
// take is bounded.
func TestSessionLogNeverBlocks(t *testing.T) {
	l := newSessionLog(func() (func(), io.Writer) { return nil, nil })
	block := make([]byte, 1<<20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			l.add(1, block)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the command waited for the log")
	}
	if l.pending > logsPending || !l.dropped {
		t.Errorf("%d bytes kept, dropped=%v", l.pending, l.dropped)
	}
	l.end()
}

func TestInteractiveShell(t *testing.T) {
	for line, want := range map[string]bool{
		"bash": true, "/bin/zsh -l": true, "pwsh.exe": true, "bash -c env": false, "sh run.sh": false, "node app.js": false, "": false,
	} {
		if got := interactiveShell(strings.Fields(line)); got != want {
			t.Errorf("%q: %v", line, got)
		}
	}
}
