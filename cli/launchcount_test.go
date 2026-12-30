package main

// What a launch costs the agent before the command starts, counted by an agent
// that does nothing else: connections, and the verbs run on them.
//
// A run used to open a connection for each thing it had to ask, in series: one
// for its session, one for the names it serves, one for what it mounts, one for
// the environment it borrows. A handshake is six round trips, so a -s with an
// --env-of spent two dozen of them on connections that asked one question and
// closed. Those questions are now asked on the connection the run already
// holds, and the count is pinned here: a fifth dial would not fail anything
// else, it would only make every launch slower on a distant cluster.

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// countingAgent plays the agent's two accounts and records what reaches them.
// says is what it answers a hello with: a version, or nothing, as an agent from
// before the answer carried one.
type countingAgent struct {
	addr     string
	says     string
	mu       sync.Mutex
	conns    map[string]int      // account -> connections
	verbs    map[string][]string // account -> first word of each command
	cmds     map[string][]string // account -> each command, whole
	live     []*ssh.ServerConn   // the tunnel account's connections, for cut
	nextPort atomic.Uint32
	// Forwards asked for and given back, all connections together.
	forwarded, cancelled atomic.Int32
}

func newCountingAgent(t *testing.T, says string) *countingAgent {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	a := &countingAgent{says: says, conns: map[string]int{}, verbs: map[string][]string{}, cmds: map[string][]string{}}
	a.nextPort.Store(40000)
	cfg := &ssh.ServerConfig{
		NoClientAuth: true, // for the download account only, as the callback says
		NoClientAuthCallback: func(c ssh.ConnMetadata) (*ssh.Permissions, error) {
			if c.User() == getUser {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("a key is required")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == sshUser {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("no such account")
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	a.addr = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go a.serve(c, cfg)
		}
	}()
	return a
}

func (a *countingAgent) serve(c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		c.Close()
		return
	}
	defer sc.Close()
	a.mu.Lock()
	a.conns[sc.User()]++
	if sc.User() == sshUser {
		a.live = append(a.live, sc)
	}
	a.mu.Unlock()
	// The forwards this connection holds: cluster port -> the agent port given.
	var fmu sync.Mutex
	forwards := map[string]uint32{}
	go func() {
		for r := range reqs {
			switch r.Type {
			case "plug-session@softwarity.io":
				var said []byte
				if a.says != "" {
					said = ssh.Marshal(struct{ Version string }{a.says})
				}
				_ = r.Reply(true, said)
			case "tcpip-forward":
				a.forwarded.Add(1)
				_ = r.Reply(true, ssh.Marshal(struct{ Port uint32 }{a.nextPort.Add(1)}))
			case "cancel-tcpip-forward":
				a.cancelled.Add(1)
				_ = r.Reply(true, nil)
			default:
				if r.WantReply {
					_ = r.Reply(true, nil)
				}
			}
		}
	}()
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			go a.session(sc, nc, func(cluster string, agent uint32) {
				fmu.Lock()
				forwards[cluster] = agent
				fmu.Unlock()
			})
		case "direct-tcpip":
			go a.direct(sc, nc, func(cluster string) (uint32, bool) {
				fmu.Lock()
				defer fmu.Unlock()
				p, ok := forwards[cluster]
				return p, ok
			})
		default:
			_ = nc.Reject(ssh.UnknownChannelType, "no")
		}
	}
}

func (a *countingAgent) session(sc *ssh.ServerConn, nc ssh.NewChannel, learn func(string, uint32)) {
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	for r := range reqs {
		if r.Type != "exec" {
			if r.WantReply {
				_ = r.Reply(false, nil)
			}
			continue
		}
		var p struct{ Command string }
		_ = ssh.Unmarshal(r.Payload, &p)
		_ = r.Reply(true, nil)
		words := strings.Fields(p.Command)
		verb := ""
		if len(words) > 0 {
			verb = words[0]
		}
		a.mu.Lock()
		a.verbs[sc.User()] = append(a.verbs[sc.User()], verb)
		a.cmds[sc.User()] = append(a.cmds[sc.User()], p.Command)
		a.mu.Unlock()
		out := "error: unknown command \"" + verb + "\""
		switch {
		case sc.User() == getUser && verb == "version":
			out = version
		case sc.User() == getUser:
		case verb == "info":
			out = "version=" + version + " image=softwarity/plug:" + version
		case verb == "stand-in":
			out = "error: none: nothing answers to " + words[1]
		case verb == "serve-name":
			// "<name> <cluster>:<agent>[,...]": a later dial of the name's port
			// on this connection comes back through that forward.
			for _, pair := range strings.Split(words[2], ",") {
				if cp, ap, ok := strings.Cut(pair, ":"); ok {
					if n, err := strconv.Atoi(ap); err == nil {
						learn(cp, uint32(n))
					}
				}
			}
			out = "dynamic"
		case verb == "mount-workload":
			out = "none"
		case verb == "mount-volume":
			// Named after the session's port, as the agent names a helper: asked
			// for again after a reconnect, it is another name.
			out = "mounted host=plug-mnt-" + words[1] + "-" + words[3] + " port=445 share=vol user=plug"
		case verb == "mount-status":
			out = "status running"
		case verb == "env-ofz":
			out = "GEO_REGION=eu\x00GEO_TIER=dev\x00"
		case verb == "unserve-name", verb == "unmount-volume":
			out = "ok"
		case verb == "resolve":
			out = "nxdomain"
		}
		_, _ = io.WriteString(ch, out+"\n")
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		return
	}
}

// direct answers a dial into the cluster. The name's own port is looped back
// to this session's forward, the way the cluster's DNS and the signpost carry
// it: that is the path check a -s makes before it says "serving".
func (a *countingAgent) direct(sc *ssh.ServerConn, nc ssh.NewChannel, forward func(string) (uint32, bool)) {
	var req struct {
		Host     string
		Port     uint32
		OrigHost string
		OrigPort uint32
	}
	if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "bad request")
		return
	}
	if req.Port == 445 {
		// A mount helper, which is up: the dial is all the client asks of it.
		if ch, reqs, err := nc.Accept(); err == nil {
			go ssh.DiscardRequests(reqs)
			ch.Close()
		}
		return
	}
	fwd, served := forward(strconv.Itoa(int(req.Port)))
	if !served {
		_ = nc.Reject(ssh.ConnectionFailed, "nothing listens there")
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	defer ch.Close()
	back, breqs, err := sc.OpenChannel("forwarded-tcpip", ssh.Marshal(struct {
		Addr  string
		Port  uint32
		OAddr string
		OPort uint32
	}{"0.0.0.0", fwd, "10.0.0.7", 50000}))
	if err != nil {
		return
	}
	go ssh.DiscardRequests(breqs)
	go func() { _, _ = io.Copy(ch, back); _ = ch.CloseWrite() }()
	_, _ = io.Copy(back, ch)
	back.Close()
}

// cut drops every connection of the tunnel account, the way a network that
// blinks does: the agent stays up, and the client finds out by itself.
func (a *countingAgent) cut() {
	a.mu.Lock()
	live := a.live
	a.live = nil
	a.mu.Unlock()
	for _, sc := range live {
		sc.Close()
	}
}

// commands is each command the tunnel account ran that starts with prefix.
func (a *countingAgent) commands(prefix string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, c := range a.cmds[sshUser] {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// seen is what reached the agent so far.
func (a *countingAgent) seen() (conns map[string]int, verbs map[string][]string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	conns, verbs = map[string]int{}, map[string][]string{}
	for k, v := range a.conns {
		conns[k] = v
	}
	for k, v := range a.verbs {
		verbs[k] = append([]string(nil), v...)
	}
	return conns, verbs
}

func count(words []string, w string) int {
	n := 0
	for _, x := range words {
		if x == w {
			n++
		}
	}
	return n
}

// launch is everything a run does between its first word to the agent and its
// command: the launcher's question, the run's own connection, the session. The
// two ways a run holds its connection are the two a machine has: the datapath
// in this process (Linux, Windows without the service), or a connection that
// is only its session, beside a datapath it shares (macOS, the service).
func launch(t *testing.T, a *countingAgent, shared bool, exposes []string, envOf string) (stop func()) {
	t.Helper()
	return launchWith(t, a, shared, func(cfg *config) {
		cfg.exposes = exposeSpecs(exposes...)
		cfg.envPolicy.from = envOf
	})
}

// launchWith is launch for a run the caller describes.
func launchWith(t *testing.T, a *countingAgent, shared bool, describe func(*config)) (stop func()) {
	t.Helper()
	host, port, _ := net.SplitHostPort(a.addr)
	cfg := config{host: host, port: port}
	describe(&cfg)
	cfg.session = newRunSession(cfg)
	if _, err := agentVersion(cfg); err != nil {
		t.Fatalf("the launcher's version question: %v", err)
	}
	var run *runConn
	var release func()
	if shared {
		r, rel, err := holdSession(cfg)
		if err != nil {
			t.Fatalf("holding the session: %v", err)
		}
		run, release = r, rel
	} else {
		tr, err := dialTunnel(cfg)
		if err != nil {
			t.Fatalf("the datapath's connection: %v", err)
		}
		run, release = &runConn{cfg: cfg, held: tunnelSession{tr}}, func() { tr.Close() }
	}
	end, err := startSession(cfg, run, []string{"true"})
	if err != nil {
		release()
		t.Fatalf("starting the session: %v", err)
	}
	return func() { end(); release() }
}

func TestALaunchOpensNoConnectionItDoesNotKeep(t *testing.T) {
	cases := []struct {
		name    string
		exposes []string
		envOf   string
		conns   int // on the tunnel account: the run's own, and one for the names it serves
		// The forwards held when the command starts (one per name served), and
		// the ones opened and given back before it: the liveness of mounts that
		// turned out to be none, on the run's connection, which stays.
		kept, givenBack int32
	}{
		{name: "-c", conns: 1},
		{name: "-c --env-of=db", envOf: "db", conns: 1, givenBack: 1},
		{name: "-s api:8080:3000", exposes: []string{"api:8080:3000"}, conns: 2, kept: 1, givenBack: 1},
		{name: "-s api:8080:3000 --env-of=db", exposes: []string{"api:8080:3000"}, envOf: "db", conns: 2, kept: 1, givenBack: 1},
	}
	for _, shared := range []bool{false, true} {
		for _, c := range cases {
			how := "the datapath in this process"
			if shared {
				how = "a shared datapath"
			}
			t.Run(c.name+", "+how, func(t *testing.T) {
				sandboxHome(t)
				sandboxTemp(t)
				installFakeSMB(t)
				autoMounts = map[string]struct {
					dir    string
					mounts []volumeMount
				}{}
				lines := captureStderr(t)
				a := newCountingAgent(t, "3.2.0")
				stop := launch(t, a, shared, c.exposes, c.envOf)
				time.Sleep(100 * time.Millisecond) // what was sent without waiting for its answer
				conns, verbs := a.seen()
				forwarded, cancelled := a.forwarded.Load(), a.cancelled.Load()
				stop()
				out := lines()

				if cancelled != c.givenBack || forwarded-cancelled != c.kept {
					t.Errorf("%d forward(s) asked for and %d given back before the command, want %d given back and %d kept:\n%s",
						forwarded, cancelled, c.givenBack, c.kept, out)
				}

				if conns[getUser] != 1 {
					t.Errorf("%d connection(s) on the download account, want the launcher's one", conns[getUser])
				}
				if conns[sshUser] != c.conns {
					t.Errorf("%d connection(s) on the tunnel account before the command, want %d\nverbs: %v\n%s",
						conns[sshUser], c.conns, verbs[sshUser], out)
				}
				if n := count(verbs[sshUser], "version"); n != 0 {
					t.Errorf("the agent said its version with the hello and was still asked %d time(s): %v", n, verbs[sshUser])
				}
				want := 0
				if c.envOf != "" {
					want = 1
				}
				if n := count(verbs[sshUser], "env-ofz"); n != want {
					t.Errorf("the environment was asked for %d time(s), want %d: %v", n, want, verbs[sshUser])
				}
				if len(c.exposes) > 0 && count(verbs[sshUser], "serve-name") != 1 {
					t.Errorf("the name was not served once: %v\n%s", verbs[sshUser], out)
				}
			})
		}
	}
}

// Against an agent from before the hello carried its version, the same
// connections, and no question about it: the tunnel account of no agent ever
// answered one, and each cost that agent a process.
func TestALaunchAgainstAnAgentThatDoesNotSayItsVersion(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	installFakeSMB(t)
	autoMounts = map[string]struct {
		dir    string
		mounts []volumeMount
	}{}
	lines := captureStderr(t)
	a := newCountingAgent(t, "")
	stop := launch(t, a, false, []string{"api:8080:3000"}, "db")
	time.Sleep(200 * time.Millisecond) // long enough for a question to have been sent, were one sent
	conns, verbs := a.seen()
	stop()
	out := lines()
	if conns[sshUser] != 2 {
		t.Errorf("%d connection(s) on the tunnel account, want 2\n%s", conns[sshUser], out)
	}
	if n := count(verbs[sshUser], "version"); n != 0 {
		t.Errorf("an agent that does not say its version was asked %d time(s) on an account that has no such verb: %v", n, verbs[sshUser])
	}
	if count(verbs[sshUser], "serve-name") != 1 || count(verbs[sshUser], "env-ofz") != 1 {
		t.Errorf("the session did not start as it does against any agent: %v\n%s", verbs[sshUser], out)
	}
}
