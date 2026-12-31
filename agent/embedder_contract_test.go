package agent_test

// THE CONTRACT WITH AN EMBEDDER, written from outside the package.
//
// A gateway links this package as a library and runs the agent inside its own
// process (Meerkat does, in its hosted flavour). It is built against a release
// of plug and released on its own: by the time its tests meet a change made
// here, that change is published. So what it uses is pinned here, in a file
// that sees the exported names and nothing else, written the way the gateway
// writes it. The tests beside this one are inside the package: a rename goes
// through them without a word, and through this file it does not compile.
//
// What is pinned: Start and its Config (the fields a gateway sets, and what
// each one gives), Main and Preflight as values, the Host and SessionHost a
// gateway implements, the fields it reads off NameEvent and SessionEvent, and
// the two things it asks of a Control. Changing any of it is a decision to
// take with the embedder, not a refactoring.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/softwarity/plug/agent"
	"golang.org/x/crypto/ssh"
)

// gateway is an embedder's Host: it holds the host key, says who a key is, and
// is told what is served and which runs are open.
type gateway struct {
	key     ssh.Signer
	members map[string]string // fingerprint -> who

	mu       sync.Mutex
	served   []agent.NameEvent
	unserved []string
	opened   chan agent.SessionEvent
	closed   chan agent.SessionEvent
}

func (g *gateway) HostKey() (ssh.Signer, error) { return g.key, nil }

func (g *gateway) Verify(key ssh.PublicKey) (string, bool) {
	who, ok := g.members[ssh.FingerprintSHA256(key)]
	return who, ok
}

func (g *gateway) Served(e agent.NameEvent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.served = append(g.served, e)
}

func (g *gateway) Unserved(name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.unserved = append(g.unserved, name)
}

func (g *gateway) SessionOpened(e agent.SessionEvent) { g.opened <- e }
func (g *gateway) SessionClosed(e agent.SessionEvent) { g.closed <- e }

// The shapes, said once where the compiler reads them.
var (
	_ agent.Host                                = (*gateway)(nil)
	_ agent.SessionHost                         = (*gateway)(nil)
	_ func()                                    = agent.Main
	_ func() error                              = agent.Preflight
	_ func(context.Context, agent.Config) error = agent.Start
	_ func() *agent.Control                     = agent.NewControl
	_ interface {
		CloseSession(id, reason string) bool
		CloseKey(fingerprint, reason string) int
	} = (*agent.Control)(nil)
)

// console is what a gateway makes of the two events for its own screens: every
// field it reads, by name and by type.
func console(n agent.NameEvent, s agent.SessionEvent) (string, []string, bool, time.Time, string, string, string, string, bool, bool, string, string) {
	return n.Name + n.Who + n.Session, n.Ports, n.Parked, n.Since,
		s.ID, s.Who, s.Key, s.From + s.Version, s.Serves, s.Docker, string(s.End), s.Reason
}

func newKey(t *testing.T) (ssh.Signer, ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, signer.PublicKey()
}

// member is one connection of a run, as a plug client makes it: the notices
// the agent sends it are kept.
type member struct {
	*ssh.Client
	notices chan string
}

func connectAs(t *testing.T, addr, user string, auth ...ssh.AuthMethod) (*member, error) {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	sc, chans, reqs, err := ssh.NewClientConn(nc, addr, &ssh.ClientConfig{
		User: user, Auth: auth, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
	})
	if err != nil {
		nc.Close()
		return nil, err
	}
	m := &member{notices: make(chan string, 4)}
	rest := make(chan *ssh.Request)
	go func() {
		defer close(rest)
		for r := range reqs {
			if r.Type == "plug-closed@softwarity.io" {
				var p struct{ Reason string }
				_ = ssh.Unmarshal(r.Payload, &p)
				_ = r.Reply(true, nil)
				m.notices <- p.Reason
				continue
			}
			rest <- r
		}
	}()
	m.Client = ssh.NewClient(sc, chans, rest)
	t.Cleanup(func() { m.Close() })
	return m, nil
}

func ask(t *testing.T, cl *ssh.Client, verb string) string {
	t.Helper()
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatalf("%s: %v", verb, err)
	}
	defer sess.Close()
	out, err := sess.Output(verb)
	if err != nil {
		t.Fatalf("%s: %v (%q)", verb, err, out)
	}
	return strings.TrimSpace(string(out))
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5s", what)
		}
	}
}

func TestAGatewayRunsTheAgentThroughItsExportedNamesAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the agent only ever runs in a Linux container")
	}
	hostKey, _ := newKey(t)
	alice, alicePub := newKey(t)
	stranger, _ := newKey(t)
	g := &gateway{
		key:     hostKey,
		members: map[string]string{ssh.FingerprintSHA256(alicePub): "alice"},
		opened:  make(chan agent.SessionEvent, 4),
		closed:  make(chan agent.SessionEvent, 4),
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	// A gateway's verb command is itself, started again with a hidden word: it
	// answers the request the agent hands it in the environment. This one says
	// what it was handed, and "dynamic" to a name it is asked to serve.
	verb := `case "$SSH_ORIGINAL_COMMAND" in
serve-name\ *) echo dynamic ;;
*) printf '%s|%s|%s|%s' "$SSH_ORIGINAL_COMMAND" "$PLUG_WHO" "$PLUG_ACCOUNT" "$PLUG_VERSION" ;;
esac`
	ctl := agent.NewControl()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- agent.Start(ctx, agent.Config{
			Host:                g,
			Control:             ctl,
			Addr:                addr,
			Version:             "9.9.9",
			SignpostImage:       "softwarity/plug:9.9.9",
			NoSelfUpdate:        true,
			VerbCommand:         []string{"/bin/sh", "-c", verb},
			KeyInstruction:      "send your key to the gateway's console",
			Logf:                func(string, ...any) {},
			RequireOrchestrator: false,
		})
	}()
	defer cancel()
	within(t, "the agent listens where the gateway said", func() bool {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return err == nil
	})

	// Who gets in is the Host's word.
	if _, err := connectAs(t, addr, "plug", ssh.PublicKeys(stranger)); err == nil {
		t.Fatal("a key the gateway does not know opened the tunnel account")
	}
	cl, err := connectAs(t, addr, "plug", ssh.PublicKeys(alice))
	if err != nil {
		t.Fatalf("a key the gateway knows was refused: %v", err)
	}

	// A run presents itself, and the gateway is told of it with what it shows.
	const run = "0123456789abcdef0123456789abcdef"
	ok, answer, err := cl.SendRequest("plug-session@softwarity.io", true,
		ssh.Marshal(struct {
			ID, Version    string
			Serves, Docker bool
		}{run, "9.9.9", true, false}))
	if err != nil || !ok {
		t.Fatalf("the run was not taken: ok=%v err=%v", ok, err)
	}
	var said struct{ Version string }
	if ssh.Unmarshal(answer, &said) != nil || said.Version != "9.9.9" {
		t.Errorf("the agent answered the run with version %q, want the gateway's 9.9.9", said.Version)
	}
	select {
	case e := <-g.opened:
		if e.ID != run || e.Who != "alice" || e.Key != ssh.FingerprintSHA256(alicePub) || e.Version != "9.9.9" || !e.Serves || e.Docker || e.From == "" || e.Since.IsZero() {
			t.Errorf("the gateway was told of the run as %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway was not told a run opened")
	}

	// A verb reaches the gateway's own command, with the request and who asks.
	if got := ask(t, cl.Client, "resolve orders"); got != "resolve orders|alice|plug|9.9.9" {
		t.Errorf("the verb command was handed %q, want the request, who asks, the account and the version", got)
	}
	// With no DownloadCommand, the anonymous account is answered by the same
	// command, told which account it serves.
	get, err := connectAs(t, addr, "get")
	if err != nil {
		t.Fatalf("the download account is open unless the gateway closes it: %v", err)
	}
	if got := ask(t, get.Client, "version"); got != "version||get|9.9.9" {
		t.Errorf("the download account's command was handed %q", got)
	}

	// A name served is said to the gateway, with the run it belongs to.
	if got := ask(t, cl.Client, "serve-name orders 8080:41000 takeover"); got != "dynamic" {
		t.Fatalf("serve-name answered %q", got)
	}
	within(t, "the gateway is told the name is served", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.served) == 1
	})
	g.mu.Lock()
	e := g.served[0]
	g.mu.Unlock()
	if e.Name != "orders" || e.Who != "alice" || e.Session != run || len(e.Ports) != 1 || e.Ports[0] != "8080" || e.Parked || e.Since.IsZero() {
		t.Errorf("the gateway was told of the name as %+v", e)
	}

	// The gateway ends a run from its console: the client hears why, the name
	// is withdrawn, and the run is closed as the gateway's doing.
	if ctl.CloseSession("ffffffffffffffffffffffffffffffff", "no such run") {
		t.Error("closing a run nobody opened was reported as done")
	}
	if !ctl.CloseSession(run, "closed from the console") {
		t.Fatal("the gateway could not close a run it was told of")
	}
	select {
	case why := <-cl.notices:
		if why != "closed from the console" {
			t.Errorf("the client was told %q", why)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client was not told its run was closed")
	}
	select {
	case e := <-g.closed:
		if e.ID != run || e.End != agent.SessionClosedByHost || e.Reason != "closed from the console" || e.Ended.IsZero() {
			t.Errorf("the gateway was told the run closed as %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway was not told the run closed")
	}
	within(t, "the gateway is told the name is no longer served", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.unserved) == 1 && g.unserved[0] == "orders"
	})
	if n := ctl.CloseKey(ssh.FingerprintSHA256(alicePub), "the key was withdrawn"); n != 0 {
		t.Errorf("closing a key that holds nothing any more ended %d run(s)", n)
	}

	// And the agent stops when the gateway says so.
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("Start returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Start did not return once its context ended")
	}
	_ = console
}
