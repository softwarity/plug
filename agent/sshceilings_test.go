package agent

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// The ceilings that keep the agent inside the memory its Deployment allows
// (maxVerbs, maxVerbsWaiting, maxConnections in sshserver.go): what a developer
// sees of them is a start that takes a moment longer, never a refusal, until a
// depth only a loop reaches.

// gatedServer is an agent whose tunnel verbs say they started and then wait for
// the gate; the download account's command answers at once.
type gatedServer struct {
	srv  *sshServer
	addr string
	key  ssh.Signer
	dir  string
}

func startGated(t *testing.T, set func(*sshServer)) *gatedServer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the agent only ever runs in a Linux container")
	}
	signer, pub := newTestKey(t)
	hk, err := hostKeySigner(filepath.Join(t.TempDir(), "host_key"))
	if err != nil {
		t.Fatal(err)
	}
	g := &gatedServer{key: signer, dir: t.TempDir()}
	verb := "echo started >> " + filepath.Join(g.dir, "started") + "; while [ ! -e " + filepath.Join(g.dir, "go") + " ]; do sleep 0.02; done; printf done"
	g.srv = &sshServer{
		host:    &standaloneHost{authorized: []ssh.PublicKey{pub}},
		hostKey: hk,
		logf:    func(string, ...any) {},
		execFor: func(user string) []string {
			if user == tunnelUser {
				return []string{"/bin/sh", "-c", verb}
			}
			return []string{"/bin/sh", "-c", "printf got"}
		},
	}
	set(g.srv)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go g.srv.Serve(ln)
	g.addr = ln.Addr().String()
	// Whatever the test leaves behind its gate ends with it.
	t.Cleanup(g.open)
	return g
}

func (g *gatedServer) open() { _ = os.WriteFile(filepath.Join(g.dir, "go"), nil, 0o600) }

// started is how many verbs have started so far.
func (g *gatedServer) started() int {
	b, _ := os.ReadFile(filepath.Join(g.dir, "started"))
	return strings.Count(string(b), "\n")
}

// settlesAt waits for n verbs to have started, then holds that no other does.
func (g *gatedServer) settlesAt(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for g.started() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d verb(s) started, want %d", g.started(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if got := g.started(); got != n {
		t.Fatalf("%d verbs running at once, the ceiling is %d", got, n)
	}
}

func (g *gatedServer) waiting(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for int(g.srv.verbsWaiting.Load()) != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d verb(s) waiting, want %d", g.srv.verbsWaiting.Load(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// verbResult is one verb asked of the agent: what it printed, on which stream, and
// how it ended.
type verbResult struct {
	out, errOut string
	err         error
}

func askVerb(cl *ssh.Client) verbResult {
	sess, err := cl.NewSession()
	if err != nil {
		return verbResult{err: err}
	}
	defer sess.Close()
	var out, errOut bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errOut
	err = sess.Run("info")
	return verbResult{out.String(), errOut.String(), err}
}

func TestVerbsPastTheCeilingWaitTheirTurn(t *testing.T) {
	g := startGated(t, func(s *sshServer) { s.maxVerb = 2 })
	// Two machines, five verbs between them: the ceiling is the agent's.
	var clients []*ssh.Client
	for range 2 {
		cl, err := dial(t, g.addr, tunnelUser, ssh.PublicKeys(g.key))
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		clients = append(clients, cl)
	}
	results := make(chan verbResult, 5)
	for i := range 5 {
		go func() { results <- askVerb(clients[i%2]) }()
	}
	g.settlesAt(t, 2)
	g.waiting(t, 3)

	// The download account is not in that line: it has ceilings of its own.
	get, err := dial(t, g.addr, downloadUser)
	if err != nil {
		t.Fatal(err)
	}
	defer get.Close()
	if r := askVerb(get); r.err != nil || r.out != "got" {
		t.Errorf("a download behind a full line of verbs: %q, %v", r.out, r.err)
	}

	g.open()
	for range 5 {
		select {
		case r := <-results:
			if r.err != nil || r.out != "done" {
				t.Errorf("a verb that waited its turn: out %q, stderr %q, err %v", r.out, r.errOut, r.err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("a verb that waited never ran")
		}
	}
	if got := g.started(); got != 5 {
		t.Errorf("%d verbs ran, 5 were asked", got)
	}
}

func TestAVerbWhoseClientLeftGivesUpItsPlaceInTheLine(t *testing.T) {
	g := startGated(t, func(s *sshServer) { s.maxVerb = 1 })
	first, err := dial(t, g.addr, tunnelUser, ssh.PublicKeys(g.key))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	done := make(chan verbResult, 1)
	go func() { done <- askVerb(first) }()
	g.settlesAt(t, 1)

	for name, leave := range map[string]func(*ssh.Client, *ssh.Session){
		"its channel closed":    func(_ *ssh.Client, s *ssh.Session) { s.Close() },
		"its connection closed": func(c *ssh.Client, _ *ssh.Session) { c.Close() },
	} {
		cl, err := dial(t, g.addr, tunnelUser, ssh.PublicKeys(g.key))
		if err != nil {
			t.Fatal(err)
		}
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Start("info"); err != nil {
			t.Fatal(err)
		}
		g.waiting(t, 1)
		leave(cl, sess)
		g.waiting(t, 0)
		cl.Close()
		if got := g.started(); got != 1 {
			t.Fatalf("%s: %d verbs started, the one that left ran", name, got)
		}
	}

	g.open()
	if r := <-done; r.err != nil || r.out != "done" {
		t.Errorf("the verb that was running: %q, %v", r.out, r.err)
	}
	// Nobody was left in the line: nothing more starts once the slot is free.
	time.Sleep(300 * time.Millisecond)
	if got := g.started(); got != 1 {
		t.Errorf("%d verbs started, want the first alone", got)
	}
}

func TestTheLineOfWaitingVerbsIsBoundedToo(t *testing.T) {
	g := startGated(t, func(s *sshServer) { s.maxVerb, s.maxVerbWait = 1, 1 })
	cl, err := dial(t, g.addr, tunnelUser, ssh.PublicKeys(g.key))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	results := make(chan verbResult, 2)
	go func() { results <- askVerb(cl) }()
	g.settlesAt(t, 1)
	go func() { results <- askVerb(cl) }()
	g.waiting(t, 1)

	// Asked aside: a verb that is not refused waits behind the gate, and the
	// test would wait with it.
	third := make(chan verbResult, 1)
	go func() { third <- askVerb(cl) }()
	var r verbResult
	select {
	case r = <-third:
	case <-time.After(10 * time.Second):
		t.Fatal("the verb past the line was not refused: it waits")
	}
	var exit *ssh.ExitError
	if !asExit(r.err, &exit) || exit.ExitStatus() != 1 || !strings.Contains(r.errOut, "retry shortly") || r.out != "" {
		t.Errorf("the verb past the line: out %q, stderr %q, err %v; want a refusal that says to retry", r.out, r.errOut, r.err)
	}
	if got := g.started(); got != 1 {
		t.Errorf("%d verbs started, the refused one ran", got)
	}

	g.open()
	for range 2 {
		if r := <-results; r.err != nil || r.out != "done" {
			t.Errorf("a verb the refusal should not have touched: %q, %q, %v", r.out, r.errOut, r.err)
		}
	}
}

func asExit(err error, target **ssh.ExitError) bool {
	e, ok := err.(*ssh.ExitError)
	if ok {
		*target = e
	}
	return ok
}

func TestTheConnectionPastTheCeilingIsToldWhy(t *testing.T) {
	g := startGated(t, func(s *sshServer) { s.maxConns = 3 })
	g.open() // verbs answer at once here
	var held []*runConn
	for range 3 {
		rc, why := connect(t, g.addr, g.key, "")
		if why != "" {
			t.Fatal(why)
		}
		defer rc.cl.Close()
		held = append(held, rc)
	}

	past, _ := connect(t, g.addr, g.key, "")
	defer past.cl.Close()
	select {
	case why := <-past.notices:
		if !strings.Contains(why, "already holds 3 connections") || !strings.Contains(why, "retry shortly") {
			t.Errorf("the reason given: %q", why)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the connection past the ceiling was told nothing")
	}
	if err := past.cl.Wait(); err == nil {
		t.Error("the connection past the ceiling was left open")
	}

	// The anonymous account is counted apart: with every place of the tunnel
	// account taken, a download still gets in.
	get, err := dial(t, g.addr, downloadUser)
	if err != nil {
		t.Fatal(err)
	}
	defer get.Close()
	if r := askVerb(get); r.err != nil || r.out != "got" {
		t.Errorf("a download while the tunnel account is full: %q, %v", r.out, r.err)
	}

	// Nothing already open was touched, and a place freed is a place to take.
	var wg sync.WaitGroup
	for _, rc := range held {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := askVerb(rc.cl); r.err != nil || r.out != "done" {
				t.Errorf("a connection under the ceiling: %q, %v", r.out, r.err)
			}
		}()
	}
	wg.Wait()
	held[0].cl.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rc, _ := connect(t, g.addr, g.key, "")
		r := askVerb(rc.cl)
		rc.cl.Close()
		if r.err == nil && r.out == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no connection accepted once a place was free: %v", r.err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The anonymous account lets anybody in. Its connections have a ceiling of
// their own, so that they are never the ones that turn a member away, and the
// one past it reads why where it opens its session.
func TestDownloadConnectionsNeverTakeAMembersPlace(t *testing.T) {
	g := startGated(t, func(s *sshServer) { s.maxConns, s.maxGetAll = 2, 2 })
	g.open()
	for range 2 {
		get, err := dial(t, g.addr, downloadUser)
		if err != nil {
			t.Fatal(err)
		}
		defer get.Close()
		if r := askVerb(get); r.err != nil || r.out != "got" {
			t.Fatalf("a download under its ceiling: %q, %v", r.out, r.err)
		}
	}
	past, err := dial(t, g.addr, downloadUser)
	if err != nil {
		t.Fatal(err)
	}
	defer past.Close()
	if _, err := past.NewSession(); err == nil || !strings.Contains(err.Error(), "already holds 2 connections") {
		t.Errorf("a download past its ceiling: %v", err)
	}
	// Every download place is taken, and a member gets in all the same.
	member, why := connect(t, g.addr, g.key, "")
	if why != "" {
		t.Fatal(why)
	}
	defer member.cl.Close()
	if r := askVerb(member.cl); r.err != nil || r.out != "done" {
		t.Errorf("a member while the download account is full: %q, %v", r.out, r.err)
	}
}

// What a download connection may hold is a place for the time of a download.
// One with nothing open is closed after the grace, a session that asks nothing
// is closed after the same grace, and a download that takes longer than the
// grace is left to finish.
func TestADownloadConnectionThatDoesNothingIsClosed(t *testing.T) {
	const grace = 400 * time.Millisecond
	g := startGated(t, func(s *sshServer) {
		s.getIdle = grace
		tunnel := s.execFor
		s.execFor = func(user string) []string {
			if user == downloadUser {
				return []string{"/bin/sh", "-c", "sleep 1; printf got"}
			}
			return tunnel(user)
		}
	})
	closedWithin := func(what string, cl *ssh.Client, d time.Duration) {
		t.Helper()
		gone := make(chan struct{})
		go func() { _ = cl.Wait(); close(gone) }()
		select {
		case <-gone:
		case <-time.After(d):
			t.Errorf("%s: still open after %s, the grace is %s", what, d, grace)
		}
	}

	idle, err := dial(t, g.addr, downloadUser)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	closedWithin("a download connection with nothing open", idle, 10*grace)

	silent, err := dial(t, g.addr, downloadUser)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	if _, err := silent.NewSession(); err != nil {
		t.Fatal(err)
	}
	closedWithin("a download connection whose session asks nothing", silent, 20*grace)

	busy, err := dial(t, g.addr, downloadUser)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if r := askVerb(busy); r.err != nil || r.out != "got" {
		t.Errorf("a download longer than the grace was cut: %q, %v", r.out, r.err)
	}

	// The tunnel account is not on that clock: a member's connection may sit.
	member, why := connect(t, g.addr, g.key, "")
	if why != "" {
		t.Fatal(why)
	}
	defer member.cl.Close()
	time.Sleep(3 * grace)
	g.open()
	if r := askVerb(member.cl); r.err != nil || r.out != "done" {
		t.Errorf("a member's connection that sat idle: %q, %v", r.out, r.err)
	}
}
