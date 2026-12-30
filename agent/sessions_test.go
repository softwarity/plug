package agent

// Sessions as a host sees them, and the notice a closed one gets. Every client
// below speaks the session protocol by hand, the way plug's tunnel package
// does, so what is proven is the wire and not a helper's reading of it.

import (
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// sessionHost is fakeHost that also follows sessions.
type sessionHost struct {
	fakeHost
	opened chan SessionEvent
	closed chan SessionEvent
}

func (h *sessionHost) SessionOpened(e SessionEvent) { h.opened <- e }
func (h *sessionHost) SessionClosed(e SessionEvent) { h.closed <- e }

// sessionServer runs an agent whose host accepts every key it is given, with a
// short linger, and the Control a gateway would hold.
func sessionServer(t *testing.T, keys map[string]string) (string, *sessionHost, *Control) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the agent only ever runs in a Linux container")
	}
	hk, err := hostKeySigner(filepath.Join(t.TempDir(), "host_key"))
	if err != nil {
		t.Fatal(err)
	}
	h := &sessionHost{
		fakeHost: fakeHost{signer: hk, allowed: keys},
		opened:   make(chan SessionEvent, 8),
		closed:   make(chan SessionEvent, 8),
	}
	srv := &sshServer{
		host: h, hostKey: hk,
		logf:    func(string, ...any) {},
		execFor: func(string) []string { return []string{"/bin/sh", "-c", "printf ok"} },
		linger:  300 * time.Millisecond,
	}
	ctl := NewControl()
	ctl.attach(srv)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go srv.Serve(ln)
	return ln.Addr().String(), h, ctl
}

// runConn is one connection of a run: the client, and the notices the agent
// sent it.
type runConn struct {
	cl      *ssh.Client
	notices chan string
}

// connect dials as the tunnel user and presents session id, as plug does on
// every connection of a run. It returns the refusal's reason when the agent
// refuses the session.
func connect(t *testing.T, addr string, key ssh.Signer, id string) (*runConn, string) {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sc, chans, reqs, err := ssh.NewClientConn(nc, addr, &ssh.ClientConfig{
		User:            tunnelUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	rc := &runConn{notices: make(chan string, 1)}
	mine := make(chan *ssh.Request)
	go func() {
		defer close(mine)
		for r := range reqs {
			if r.Type == sessionClosedRequest {
				var p closedPayload
				_ = ssh.Unmarshal(r.Payload, &p)
				_ = r.Reply(true, nil)
				rc.notices <- p.Reason
				continue
			}
			mine <- r
		}
	}()
	rc.cl = ssh.NewClient(sc, chans, mine)
	if id == "" {
		return rc, ""
	}
	ok, payload, err := rc.cl.SendRequest(sessionHelloRequest, true, ssh.Marshal(helloPayload{ID: id, Version: "9.9.9"}))
	if err != nil {
		return rc, "hello failed: " + err.Error()
	}
	if !ok {
		var p closedPayload
		_ = ssh.Unmarshal(payload, &p)
		return rc, p.Reason
	}
	return rc, ""
}

func (rc *runConn) bye() {
	_, _, _ = rc.cl.SendRequest(sessionByeRequest, false, nil)
	rc.cl.Close()
}

func waitEvent(t *testing.T, ch chan SessionEvent, what string) SessionEvent {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(3 * time.Second):
		t.Fatalf("the host was never told %s", what)
		return SessionEvent{}
	}
}

func noEvent(t *testing.T, ch chan SessionEvent, what string, d time.Duration) {
	t.Helper()
	select {
	case e := <-ch:
		t.Fatalf("the host was told %s: %+v", what, e)
	case <-time.After(d):
	}
}

const runID = "0123456789abcdef"

// A run's connections are one session: it opens with the first, closes with
// the last, and a goodbye makes that close an end rather than a drop.
func TestARunIsOneSessionAcrossItsConnections(t *testing.T) {
	key, pub := newTestKey(t)
	fp := ssh.FingerprintSHA256(pub)
	addr, h, _ := sessionServer(t, map[string]string{fp: "alice"})

	first, refused := connect(t, addr, key, runID)
	if refused != "" {
		t.Fatalf("a new session was refused: %s", refused)
	}
	e := waitEvent(t, h.opened, "the session opened")
	if e.ID != runID || e.Who != "alice" || e.Key != fp || e.Version != "9.9.9" || e.From != "127.0.0.1" || e.Since.IsZero() {
		t.Errorf("opened %+v", e)
	}
	second, _ := connect(t, addr, key, runID)
	noEvent(t, h.opened, "a second session for the run's second connection", 150*time.Millisecond)

	first.bye()
	noEvent(t, h.closed, "the session closed while a connection was still open", 150*time.Millisecond)
	second.bye()
	e = waitEvent(t, h.closed, "the session ended")
	if e.ID != runID || e.End != SessionEnded || e.Ended.IsZero() {
		t.Errorf("closed %+v", e)
	}
}

// A connection that drops without a goodbye is a network until proven
// otherwise: the session waits for it, carries on when it comes back, and
// reads as dropped only when it does not.
// A run says what it does, serving names or only reaching the cluster, and
// whether it holds a container's network; the host has it with the session. A
// plug too old to say leaves it zero, and one newer than the agent, saying
// more, is still a session.
func TestARunSaysWhatItDoes(t *testing.T) {
	key, pub := newTestKey(t)
	addr, h, _ := sessionServer(t, map[string]string{ssh.FingerprintSHA256(pub): "alice"})
	type newer struct {
		ID, Version            string
		Serves, Docker, Future bool
		More                   string
	}
	for i, c := range []struct {
		name           string
		hello          func(id string) any
		serves, docker bool
	}{
		{"a -s in a container", func(id string) any { return helloPayload{ID: id, Version: "9.9.9", Serves: true, Docker: true} }, true, true},
		{"a -c", func(id string) any { return helloPayload{ID: id, Version: "9.9.9"} }, false, false},
		{"a plug that predates the fields", func(id string) any { return struct{ ID, Version string }{id, "2.29.0"} }, false, false},
		{"a plug newer than the agent", func(id string) any { return newer{id, "99.0.0", true, false, true, "x"} }, true, false},
	} {
		id := strings.Repeat("0", 15) + string(rune('a'+i))
		rc, _ := connect(t, addr, key, "")
		ok, _, err := rc.cl.SendRequest(sessionHelloRequest, true, ssh.Marshal(c.hello(id)))
		if err != nil || !ok {
			t.Errorf("%s: not a session (ok=%v err=%v)", c.name, ok, err)
			rc.cl.Close()
			continue
		}
		e := waitEvent(t, h.opened, c.name+" opening")
		if e.ID != id || e.Serves != c.serves || e.Docker != c.docker {
			t.Errorf("%s: opened %+v", c.name, e)
		}
		rc.bye()
		waitEvent(t, h.closed, c.name+" ending")
	}
}

func TestASessionWaitsForItsClientToComeBack(t *testing.T) {
	key, pub := newTestKey(t)
	addr, h, _ := sessionServer(t, map[string]string{ssh.FingerprintSHA256(pub): "alice"})

	rc, _ := connect(t, addr, key, runID)
	waitEvent(t, h.opened, "the session opened")
	rc.cl.Close()
	back, refused := connect(t, addr, key, runID)
	if refused != "" {
		t.Fatalf("a session coming back was refused: %s", refused)
	}
	noEvent(t, h.opened, "a new session for a client that came back", 100*time.Millisecond)
	noEvent(t, h.closed, "the session closed although its client came back", 400*time.Millisecond)

	back.cl.Close()
	if e := waitEvent(t, h.closed, "the session dropped"); e.End != SessionDropped {
		t.Errorf("End = %q, want %q", e.End, SessionDropped)
	}
}

// The host closes a session: the client is told why, its connection ends, the
// host hears the end with that reason, and the same run coming back is refused
// with the same words rather than let back in.
func TestAClosedSessionIsToldWhyAndStaysClosed(t *testing.T) {
	key, pub := newTestKey(t)
	addr, h, ctl := sessionServer(t, map[string]string{ssh.FingerprintSHA256(pub): "alice"})

	rc, _ := connect(t, addr, key, runID)
	waitEvent(t, h.opened, "the session opened")
	if got := ctl.Sessions(); len(got) != 1 || got[0].ID != runID {
		t.Fatalf("Sessions() = %+v", got)
	}

	const why = "closed by the gateway's administrator"
	if !ctl.CloseSession(runID, why+"\nand a second line") {
		t.Fatal("CloseSession did not find the open session")
	}
	select {
	case got := <-rc.notices:
		if got != why+" and a second line" {
			t.Errorf("the client was told %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the client was never told its session was closed")
	}
	ended := make(chan struct{})
	go func() { _ = rc.cl.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Fatal("a closed session's connection stayed open")
	}
	e := waitEvent(t, h.closed, "the session was closed")
	if e.End != SessionClosedByHost || !strings.HasPrefix(e.Reason, why) {
		t.Errorf("closed %+v", e)
	}
	if got := ctl.Sessions(); len(got) != 0 {
		t.Errorf("a closed session is still listed: %+v", got)
	}

	if _, refused := connect(t, addr, key, runID); !strings.HasPrefix(refused, why) {
		t.Errorf("the closed run came back and was answered %q", refused)
	}
	if _, refused := connect(t, addr, key, "fedcba9876543210"); refused != "" {
		t.Errorf("a new run of the same key was refused: %q", refused)
	}
	if ctl.CloseSession("ffffffffffffffff", why) {
		t.Error("CloseSession reported an unknown session as closed")
	}
}

// Withdrawing a key ends everything it has open, sessions and the connections
// that present none (a shared datapath), each told why.
func TestClosingAKeyEndsAllItHasOpen(t *testing.T) {
	key, pub := newTestKey(t)
	other, otherPub := newTestKey(t)
	fp := ssh.FingerprintSHA256(pub)
	addr, h, ctl := sessionServer(t, map[string]string{fp: "alice", ssh.FingerprintSHA256(otherPub): "bob"})

	run, _ := connect(t, addr, key, runID)
	shared, _ := connect(t, addr, key, "")
	bob, _ := connect(t, addr, other, "fedcba9876543210")
	waitEvent(t, h.opened, "a session opened")
	waitEvent(t, h.opened, "a session opened")

	if n := ctl.CloseKey(fp, "your key was removed"); n != 2 {
		t.Errorf("CloseKey ended %d, want the session and the shared connection", n)
	}
	for _, rc := range []*runConn{run, shared} {
		select {
		case got := <-rc.notices:
			if got != "your key was removed" {
				t.Errorf("told %q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("a connection of the withdrawn key was not told")
		}
	}
	if e := waitEvent(t, h.closed, "alice's session was closed"); e.Who != "alice" || e.End != SessionClosedByHost {
		t.Errorf("closed %+v", e)
	}
	if _, _, err := bob.cl.SendRequest("keepalive@openssh.com", true, nil); err != nil {
		t.Errorf("another key's session was touched: %v", err)
	}
}

// A session id belongs to the key that opened it: another key presenting it
// neither joins it nor learns it was closed.
func TestAnotherKeyCannotJoinASession(t *testing.T) {
	key, pub := newTestKey(t)
	other, otherPub := newTestKey(t)
	addr, h, ctl := sessionServer(t, map[string]string{ssh.FingerprintSHA256(pub): "alice", ssh.FingerprintSHA256(otherPub): "mallory"})

	rc, _ := connect(t, addr, key, runID)
	waitEvent(t, h.opened, "the session opened")
	intruder, refused := connect(t, addr, other, runID)
	if refused != "" {
		t.Errorf("the intruder learnt something: %q", refused)
	}
	ctl.CloseSession(runID, "closed")
	if e := waitEvent(t, h.closed, "the session was closed"); e.Who != "alice" {
		t.Errorf("closed %+v", e)
	}
	if got := ctl.Sessions(); len(got) != 0 {
		t.Errorf("the intruder's connection kept the session open: %+v", got)
	}
	if _, refused := connect(t, addr, other, runID); refused != "" {
		t.Errorf("the closed session's reason went to another key: %q", refused)
	}
	if _, refused := connect(t, addr, key, runID); refused != "closed" {
		t.Errorf("the closed session's own key was answered %q", refused)
	}
	intruder.cl.Close()
	rc.cl.Close()
}

// A Served event names the session serving it, so a host can attach a name to
// the run on its list.
func TestServedNamesItsSession(t *testing.T) {
	h := newRecordingHost()
	s, fwd := testServer(h)
	fwd.st = &connState{session: runID}

	s.announce(fwd, "alice", "serve-name orders-svc 80:41001 takeover", "dynamic")
	if e := waitServed(t, h); e.Session != runID {
		t.Errorf("Session = %q, want %q", e.Session, runID)
	}
}

// A revoke on an agent that admits by approval ends the member's runs the same
// way, in words that say who revoked them.
func TestARevokedMemberIsToldWhoRevokedThem(t *testing.T) {
	store := &memStore{}
	addr := startServer(t, newTestInviteHost(t, store))
	fra, _ := newTestKey(t)
	admin, err := join(t, addr, fra, &admissionClient{name: "francois"})
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	ali, aliPub := newTestKey(t)
	if cl, err := join(t, addr, ali, &admissionClient{name: "alice"}); err == nil {
		cl.Close()
	}
	if got := run(t, admin, "accept "+shortFP(ssh.FingerprintSHA256(aliPub))); !strings.HasPrefix(got, "ok accepted alice ") {
		t.Fatalf("accept answered %q", got)
	}

	alice, refused := connect(t, addr, ali, runID)
	if refused != "" {
		t.Fatalf("a member's run was refused: %s", refused)
	}
	run(t, admin, "revoke "+ssh.FingerprintSHA256(aliPub))
	select {
	case got := <-alice.notices:
		if got != "your key is no longer a member: revoked by francois" {
			t.Errorf("the revoked member was told %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the revoked member was never told")
	}
}

// A gateway with several replicas closes a session on all of them; one the run
// never reached still refuses it when the client, having missed the notice,
// reconnects there.
func TestAReplicaThatNeverSawTheSessionStillRefusesIt(t *testing.T) {
	key, pub := newTestKey(t)
	addr, h, ctl := sessionServer(t, map[string]string{ssh.FingerprintSHA256(pub): "alice"})

	if ctl.CloseSession(runID, "closed by the gateway's administrator") {
		t.Error("CloseSession reported a session this agent never had as open here")
	}
	if _, refused := connect(t, addr, key, runID); refused != "closed by the gateway's administrator" {
		t.Errorf("the closed run reached this replica and was answered %q", refused)
	}
	noEvent(t, h.opened, "a closed session opened", 100*time.Millisecond)
}

// A yes says which version this agent is, on the first hello of a connection
// and on any later one: the client reads it there instead of running the
// version verb on every connection it opens. An agent with no version to
// report says yes and nothing else, which is what a client from before reads.
func TestAHelloIsAnsweredWithTheAgentsVersion(t *testing.T) {
	key, pub := newTestKey(t)
	fp := ssh.FingerprintSHA256(pub)
	for _, c := range []struct{ version string }{{"3.2.0"}, {""}} {
		addr := hardeningServer(t, func(s *sshServer) {
			s.version = c.version
			s.host.(*fakeHost).allowed[fp] = "alice"
		})
		rc, _ := connect(t, addr, key, "")
		for i := 1; i <= 2; i++ {
			ok, payload, err := rc.cl.SendRequest(sessionHelloRequest, true, ssh.Marshal(helloPayload{ID: runID, Version: "9.9.9"}))
			if err != nil || !ok {
				t.Fatalf("version %q, hello %d: ok=%v err=%v", c.version, i, ok, err)
			}
			var said struct{ Version string }
			if len(payload) > 0 {
				if err := ssh.Unmarshal(payload, &said); err != nil {
					t.Fatalf("version %q, hello %d: the answer does not read: %v", c.version, i, err)
				}
			}
			if said.Version != c.version || (c.version == "" && len(payload) != 0) {
				t.Errorf("version %q, hello %d: answered %q (%d bytes)", c.version, i, said.Version, len(payload))
			}
		}
		rc.cl.Close()
	}
}

// keptHost is a host whose key outlives the agent, or says it does not.
type keptHost struct {
	fakeHost
	kept bool
}

func (h *keptHost) HostKeyKept() bool { return h.kept }

// heard connects as user and reports whether the agent said its host key is
// kept before wait ran out.
func heard(t *testing.T, addr, user string, wait time.Duration, auth ...ssh.AuthMethod) bool {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	sc, chans, reqs, err := ssh.NewClientConn(nc, addr, &ssh.ClientConfig{
		User: user, Auth: auth, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("handshake as %s: %v", user, err)
	}
	defer sc.Close()
	go func() {
		for nch := range chans {
			_ = nch.Reject(ssh.Prohibited, "no")
		}
	}()
	deadline := time.After(wait)
	for {
		select {
		case r, ok := <-reqs:
			if !ok {
				return false
			}
			if r.Type == hostKeyKeptRequest {
				if r.WantReply {
					t.Errorf("the notice asks for an answer: a client from before it existed would refuse it out loud")
				}
				if len(r.Payload) != 0 {
					t.Errorf("the notice carries %d byte(s): the protocol says it carries none", len(r.Payload))
				}
				return true
			}
			if r.WantReply {
				_ = r.Reply(false, nil)
			}
		case <-deadline:
			return false
		}
	}
}

// An agent whose host key outlives it says so to the clients it lets in, and
// to nobody else: not when its key is made afresh at each start, where every
// restart would then read as an impostor, and not to the anonymous account,
// which keeps no pin a notice could harden.
func TestAnAgentThatKeepsItsHostKeySaysSoToWhoItLetsIn(t *testing.T) {
	key, pub := newTestKey(t)
	fp := ssh.FingerprintSHA256(pub)
	serve := func(host func(signer ssh.Signer) Host) string {
		return hardeningServer(t, func(s *sshServer) { s.host = host(s.hostKey) })
	}
	allowed := map[string]string{fp: "alice"}

	kept := serve(func(k ssh.Signer) Host { return &keptHost{fakeHost: fakeHost{signer: k, allowed: allowed}, kept: true} })
	if !heard(t, kept, tunnelUser, 3*time.Second, ssh.PublicKeys(key)) {
		t.Error("a member of an agent that keeps its host key was not told so")
	}
	if heard(t, kept, downloadUser, 200*time.Millisecond) {
		t.Error("the anonymous account was told about the host key")
	}

	notKept := serve(func(k ssh.Signer) Host {
		return &keptHost{fakeHost: fakeHost{signer: k, allowed: allowed}, kept: false}
	})
	if heard(t, notKept, tunnelUser, 200*time.Millisecond, ssh.PublicKeys(key)) {
		t.Error("an agent whose key does not outlive it said it does")
	}

	plain := serve(func(k ssh.Signer) Host { return &fakeHost{signer: k, allowed: allowed} })
	if heard(t, plain, tunnelUser, 200*time.Millisecond, ssh.PublicKeys(key)) {
		t.Error("a host that says nothing about its key was announced as keeping it")
	}
}

// The agent that admits by approval keeps its key with its members, and says
// so only from a start that FOUND the key in the store: told on the run that
// made it, its clients would refuse this very agent the day the store turned
// out not to have held it (see HostKeyKept).
func TestTheInviteAgentSaysItsKeyIsKeptOnceAStartFoundItInTheStore(t *testing.T) {
	store := &memStore{}
	quiet := func(string, ...any) {}
	h, err := newInviteHost(nil, store, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if h.HostKeyKept() {
		t.Error("kept, before there is a key at all")
	}
	first, err := h.HostKey()
	if err != nil {
		t.Fatal(err)
	}
	if store.roster(t).HostKey == "" {
		t.Fatal("the key was not written with the roster")
	}
	if h.HostKeyKept() {
		t.Error("the run that made the key says it is kept: it has never been read back")
	}
	again, err := newInviteHost(nil, store, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if again.HostKeyKept() {
		t.Error("kept, before this start answered with a key")
	}
	second, err := again.HostKey()
	if err != nil {
		t.Fatal(err)
	}
	if string(first.PublicKey().Marshal()) != string(second.PublicKey().Marshal()) {
		t.Error("the next start does not answer with the kept key")
	}
	if !again.HostKeyKept() {
		t.Error("a start that found its key in the store does not say it is kept")
	}
	var _ KeptHostKey = h
}

// A store that cannot be written never holds the key, whatever the run does.
func TestAnInviteAgentWhoseStoreRefusesWritesNeverSaysItsKeyIsKept(t *testing.T) {
	store := &gatedStore{saveErr: errors.New("forbidden")}
	h, err := newInviteHost(nil, store, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.HostKey(); err != nil {
		t.Fatalf("an agent must still start on a store it cannot write: %v", err)
	}
	if h.HostKeyKept() {
		t.Error("the key could not be written and is said to be kept")
	}
}

// The store is shared with whoever else writes it. An agent from before the
// key lived there rewrites the members without it (the old pod, while a
// rollout overlaps the two): the key is put back, and is not said to be kept
// while it is missing. Another key there is another agent's: never ours to
// claim.
func TestAnInviteAgentStopsSayingItsKeyIsKeptWhenTheStoreLosesIt(t *testing.T) {
	quiet := func(string, ...any) {}
	started := func(t *testing.T) (*inviteHost, *memStore, *time.Time) {
		t.Helper()
		store := &memStore{}
		maker, err := newInviteHost(nil, store, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := maker.HostKey(); err != nil {
			t.Fatal(err)
		}
		h, err := newInviteHost(nil, store, quiet)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		h.now = func() time.Time { return now }
		if _, err := h.HostKey(); err != nil {
			t.Fatal(err)
		}
		if !h.HostKeyKept() {
			t.Fatal("a start that found its key does not say it is kept")
		}
		return h, store, &now
	}
	// rewrite puts back a roster as another writer would leave it, and lets
	// the host's next look at its members read it.
	rewrite := func(t *testing.T, h *inviteHost, store *memStore, now *time.Time, hostKey string) {
		t.Helper()
		r := store.roster(t)
		r.HostKey = hostKey
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.save(b); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(2 * rosterFresh)
		_, pub := newTestKey(t)
		h.Verify(pub)
	}

	t.Run("rewritten without it, it is written back", func(t *testing.T) {
		h, store, now := started(t)
		mine := store.roster(t).HostKey
		rewrite(t, h, store, now, "")
		// Written back on its own, without anybody waiting for the store.
		deadline := time.Now().Add(5 * time.Second)
		for store.roster(t).HostKey == "" && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := store.roster(t).HostKey; got != mine {
			t.Fatalf("the key was not written back (the store holds %d bytes of key)", len(got))
		}
		deadline = time.Now().Add(5 * time.Second)
		for !h.HostKeyKept() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !h.HostKeyKept() {
			t.Error("the key is back in the store and is not said to be kept again")
		}
	})
	t.Run("while it is missing, it is not said to be kept", func(t *testing.T) {
		h, _, now := started(t)
		gated := &gatedStore{}
		gated.b = append([]byte(nil), h.store.(*memStore).text()...)
		h.store = gated
		gated.shut()
		defer gated.open()
		r := gated.roster(t)
		r.HostKey = ""
		b, _ := json.Marshal(r)
		_ = gated.memStore.save(b)
		*now = now.Add(2 * rosterFresh)
		_, pub := newTestKey(t)
		h.Verify(pub)
		if h.HostKeyKept() {
			t.Error("the store was read back without the key, the write that puts it back has not gone through, and it is said to be kept")
		}
	})
	t.Run("another key there is never ours to claim", func(t *testing.T) {
		h, store, now := started(t)
		other, err := newInviteHost(nil, &memStore{}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.HostKey(); err != nil {
			t.Fatal(err)
		}
		rewrite(t, h, store, now, other.store.(*memStore).roster(t).HostKey)
		if h.HostKeyKept() {
			t.Error("the store holds another agent's key and ours is said to be kept")
		}
	})
}

// The real host behind the real server: a member of an agent that found its
// key in the store hears that it is kept, and a member of the run that made
// the key does not.
func TestAMemberOfAnInviteAgentHearsItsKeyIsKeptFromTheSecondStart(t *testing.T) {
	key, _ := newTestKey(t)
	me := &admissionClient{name: "alice"}
	store := &memStore{}
	serve := func() string {
		h := newTestInviteHost(t, store)
		// What Start does first: the agent answers with the key the host keeps.
		if _, err := h.HostKey(); err != nil {
			t.Fatal(err)
		}
		return startServer(t, h)
	}
	first := serve()
	// The first key to connect becomes the member.
	if heard(t, first, tunnelUser, 300*time.Millisecond, ssh.PublicKeys(key), me.auth()) {
		t.Error("the run that made the key told its member it is kept")
	}
	if n := len(store.roster(t).Members); n != 1 {
		t.Fatalf("the first key did not become the member: %d member(s)", n)
	}
	second := serve()
	if !heard(t, second, tunnelUser, 3*time.Second, ssh.PublicKeys(key), me.auth()) {
		t.Error("the member of an agent that found its key in the store was not told it is kept")
	}
}
