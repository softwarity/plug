package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// The stand-in, seen from the session (agent/standin.go has the cluster side).
//
// A -s on a deployed name puts a stand-in in the workload's own place: the
// workload is stopped, its pod keeps its name, labels and volumes, and what
// runs in it relays the traffic here, serves its files, and writes the
// command's output as its own log. The agent puts it there (the stand-in
// verb); what it needs to know that changes with every connection, where to
// relay and with which credential to serve the files, this side tells it, over
// a connection to its control port that then carries the output.
//
// Whoever cannot be replaced that way (a name nothing is deployed behind, a
// bare pod) is served as before: serve-name, and a share of its own.

// standinReply is what the verb answered.
type standinReply struct {
	workload  string
	port      string
	hosts     []string
	relays    map[string]string // container port -> the agent's address
	allow     string
	shareHost string
	sharePort string
	share     string
	files     []string
	volumes   []string
}

var (
	// errStandinNone: nothing deployed to stand in for, which is no news.
	errStandinNone = errors.New("nothing to stand in for")
	errStandinHeld = errors.New("another session holds the name")
)

// errStandinUnsupported: what is deployed behind the name cannot be replaced,
// and why.
type errStandinUnsupported struct{ why string }

func (e errStandinUnsupported) Error() string { return e.why }

func parseStandinReply(out string) (standinReply, []string, error) {
	var notes []string
	last := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if n, ok := strings.CutPrefix(line, "# "); ok {
			notes = append(notes, n)
		} else if line != "" {
			last = line
		}
	}
	r := standinReply{relays: map[string]string{}}
	if msg, ok := strings.CutPrefix(last, "error:"); ok {
		msg = strings.TrimSpace(msg)
		if why, ok := strings.CutPrefix(msg, "unsupported: "); ok {
			return r, notes, errStandinUnsupported{why}
		}
		// An agent without the verb says so in its own words.
		if strings.HasPrefix(msg, "none: ") || strings.HasPrefix(msg, "unknown command") {
			return r, notes, errStandinNone
		}
		if strings.Contains(msg, "another live session") {
			return r, notes, fmt.Errorf("%w: %s", errStandinHeld, msg)
		}
		return r, notes, errors.New(msg)
	}
	f := strings.Fields(last)
	if len(f) == 0 || f[0] != "stand-in" {
		return r, notes, fmt.Errorf("unexpected answer from the agent: %q", last)
	}
	for _, kv := range f[1:] {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "workload":
			r.workload = v
		case "port":
			r.port = v
		case "host":
			r.hosts = append(r.hosts, v)
		case "relay":
			port, to, _ := strings.Cut(v, "=")
			r.relays[port] = to
		case "allow":
			r.allow = v
		case "share-host":
			r.shareHost = v
		case "share-port":
			r.sharePort = v
		case "share":
			r.share = v
		case "file":
			r.files = append(r.files, v)
		case "volume":
			r.volumes = append(r.volumes, v)
		}
	}
	if r.port == "" || len(r.hosts) == 0 {
		return r, notes, fmt.Errorf("incomplete answer from the agent: %q", last)
	}
	return r, notes, nil
}

// standinID is what makes a stand-in this run's: the identity the agent knows
// it by, the token its control port asks for, and the credential of its share.
type standinID struct{ session, token, pass string }

const (
	standinSessionEnv = "PLUG_CORE_STANDIN_SESSION"
	standinTokenEnv   = "PLUG_CORE_STANDIN_TOKEN"
)

// thisStandinID is minted once per run. A --dockerrun's sidecar is given its
// CLI's, which reaches the same stand-in.
var thisStandinID = sync.OnceValue(func() standinID {
	id := standinID{os.Getenv(standinSessionEnv), os.Getenv(standinTokenEnv), mintMountPass()}
	if id.session == "" || id.token == "" {
		id.session, id.token = mintHex(16), mintHex(24)
	}
	return id
})

func mintHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// shareUser is the user name that goes with a share's password, the agent's
// own derivation (agent/mount.go, mountUser).
func shareUser(pass string) string {
	sum := sha256.Sum256([]byte("plug mount user " + pass))
	return "plug-" + hex.EncodeToString(sum[:4])
}

// standin is one name this session holds through a stand-in.
type standin struct {
	name string
	tr   sessionTransport
	id   standinID
	// group is the name's mappings; empty in a process that only attaches to
	// the stand-in another one of the session holds.
	group    []exposedMapping
	leaveOut string

	kick chan struct{}
	// onAsked is run after each answer of the agent past the first.
	onAsked func()

	mu     sync.Mutex
	reply  standinReply
	conns  map[string]net.Conn // by host
	closed bool
	lost   bool
	// onLost are run once when the cluster takes the workload back in the
	// middle of the session (whenLost).
	onLost []func()
}

var standins = struct {
	sync.Mutex
	order []*standin
}{}

// standinOf is the stand-in this process holds for name, nil without one.
func standinOf(name string) *standin {
	standins.Lock()
	defer standins.Unlock()
	for _, s := range standins.order {
		if s.name == name && s.held() {
			return s
		}
	}
	return nil
}

func (s *standin) held() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && !s.lost
}

// whenLost registers f for the moment the workload is taken back.
func (s *standin) whenLost(f func()) {
	s.mu.Lock()
	lost := s.lost
	if !lost {
		s.onLost = append(s.onLost, f)
	}
	s.mu.Unlock()
	if lost {
		f()
	}
}

// verb is the request, read from the mappings' current ports at each call.
func (s *standin) verb() string {
	pairs := "-"
	if len(s.group) > 0 {
		pairs = portPairs(s.group)
	}
	v := "stand-in " + s.name + " " + pairs + " " + s.id.session + " " + s.id.token
	if s.leaveOut != "" {
		v += " " + s.leaveOut
	}
	return v
}

func (s *standin) ask() (standinReply, []string, error) {
	out, err := s.tr.ExecAll(s.verb())
	if err != nil {
		return standinReply{}, nil, err
	}
	return parseStandinReply(out)
}

// standinLeaveOut is what of the workload's mounts this session does not want.
func standinLeaveOut(p mountPolicy) string {
	if p.off {
		return "/"
	}
	return leaveOutArg(p)
}

// standinHelloWait bounds the exchange that opens a control connection.
var standinHelloWait = 10 * time.Second

// connect opens the control connection of every pod that has none, and closes
// those of the pods that are gone.
func (s *standin) connect() error {
	s.mu.Lock()
	r := s.reply
	for h, c := range s.conns {
		if !containsString(r.hosts, h) {
			c.Close()
			delete(s.conns, h)
		}
	}
	s.mu.Unlock()
	hello := map[string]any{"token": s.id.token, "relays": r.relays, "allow": r.allow}
	if len(r.files)+len(r.volumes) > 0 && !sidecarCore() {
		hello["user"], hello["pass"] = shareUser(s.id.pass), s.id.pass
	}
	line, err := json.Marshal(hello)
	if err != nil {
		return err
	}
	for _, h := range r.hosts {
		c, err := s.hello(net.JoinHostPort(h, r.port), append(line, '\n'))
		if err != nil {
			return fmt.Errorf("the stand-in at %s: %w", h, err)
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			c.Close()
			return nil
		}
		if old := s.conns[h]; old != nil {
			old.Close()
		}
		s.conns[h] = c
		s.mu.Unlock()
		// Nothing more is ever said on it: a read that ends is the pod gone.
		go func() {
			_, _ = c.Read(make([]byte, 1))
			s.dropConn(h, c)
		}()
	}
	return nil
}

func (s *standin) hello(addr string, line []byte) (net.Conn, error) {
	c, err := s.tr.DialClusterTimeout(addr, standinHelloWait)
	if err != nil {
		return nil, err
	}
	// Not a deadline: a channel of the tunnel has none.
	t := time.AfterFunc(standinHelloWait, func() { c.Close() })
	defer t.Stop()
	if _, err := c.Write(line); err != nil {
		c.Close()
		return nil, err
	}
	// One byte at a time would do as well: nothing follows the answer.
	said, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("it did not answer: %w", err)
	}
	if said = strings.TrimSpace(said); said != "ok" {
		c.Close()
		return nil, errors.New(strings.TrimPrefix(said, "error: "))
	}
	return c, nil
}

// dropConn forgets a connection that ended and has the pod looked for again.
func (s *standin) dropConn(host string, c net.Conn) {
	c.Close()
	s.mu.Lock()
	mine := s.conns[host] == c
	if mine {
		delete(s.conns, host)
	}
	s.mu.Unlock()
	if mine {
		s.poke()
	}
}

func (s *standin) poke() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// logConn is the pod the output goes to: ONE of them, so a line is in the log
// once however many replicas there are.
func (s *standin) logConn() (string, net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range s.reply.hosts {
		if c := s.conns[h]; c != nil {
			return h, c
		}
	}
	return "", nil
}

// standinRetry is the pause between two attempts to find a stand-in again.
var standinRetry = 2 * time.Second

// maintain keeps the stand-in told where to relay for the length of the
// session: after a reconnection to the agent, whose ports are new, and after
// the pod was replaced (an image released, a node drained).
func (s *standin) maintain() {
	for _, ex := range s.group {
		ex.OnRearm(s.poke)
	}
	settle, retry := rearmSettle, standinRetry
	go func() {
		said := ""
		for range s.kick {
			time.Sleep(settle)
			for s.held() {
				select {
				case <-s.kick:
				default:
				}
				err := s.again()
				if err == nil {
					if said != "" {
						info("%s: the stand-in is reached again", s.name)
						said = ""
					}
					break
				}
				if !s.held() {
					return
				}
				var gone errStandinUnsupported
				switch {
				case errors.As(err, &gone), errors.Is(err, errStandinNone):
					s.lose(err)
					return
				case errors.Is(err, errStandinHeld):
					info("WARNING %s went to another session: nothing reaches this one through it any more (%v)", s.name, err)
					s.lose(nil)
					return
				}
				if msg := err.Error(); msg != said {
					said = msg
					info("WARNING %s: its stand-in is out of reach, trying again: %v", s.name, err)
				}
				time.Sleep(retry)
			}
			if !s.held() {
				return
			}
		}
	}()
}

func (s *standin) again() error {
	r, _, err := s.ask()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.reply = r
	s.mu.Unlock()
	if err := s.connect(); err != nil {
		return err
	}
	if s.onAsked != nil {
		s.onAsked()
	}
	return nil
}

// lose ends the stand-in in the middle of the session. With a reason, the
// name is served the other way from here on.
func (s *standin) lose(why error) {
	s.mu.Lock()
	s.lost = true
	after := s.onLost
	conns := s.conns
	s.conns = map[string]net.Conn{}
	s.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
	if why == nil {
		return
	}
	info("WARNING %s: the deployed workload is back and runs beside this session: %v", s.name, why)
	info("        its requests come here again, its log no longer has your command's output.")
	for _, f := range after {
		f()
	}
}

// close ends this side of it; the workload is put back by unserve-name.
func (s *standin) close() {
	s.mu.Lock()
	s.closed = true
	conns := s.conns
	s.conns = map[string]net.Conn{}
	s.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
	s.poke()
	standins.Lock()
	defer standins.Unlock()
	for i, o := range standins.order {
		if o == s {
			standins.order = append(standins.order[:i:i], standins.order[i+1:]...)
			break
		}
	}
}

// shareReply is the stand-in's share as the mount code reads one.
func (s *standin) shareReply() (mountReply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.reply
	if len(r.files)+len(r.volumes) == 0 {
		return mountReply{}, errShareNone
	}
	m := mountReply{host: r.shareHost, port: r.sharePort, share: r.share, user: shareUser(s.id.pass), files: r.files, volumes: r.volumes}
	if err := m.check(); err != nil {
		return mountReply{}, fmt.Errorf("unexpected answer from the agent about the share of %s: %v", s.name, err)
	}
	return m, nil
}

// takeStandin puts a stand-in in name's place, or says why not. It returns
// once the workload is gone and the stand-in told where to relay.
func takeStandin(tr sessionTransport, name string, group []exposedMapping, p mountPolicy, ask func(*standin) (standinReply, []string, error)) (*standin, error) {
	s := &standin{name: name, tr: tr, id: thisStandinID(), group: group, leaveOut: standinLeaveOut(p),
		kick: make(chan struct{}, 1), conns: map[string]net.Conn{}}
	if s.id.session == "" || s.id.token == "" || s.id.pass == "" {
		return nil, errors.New("no entropy to mint the session's credential")
	}
	type answer struct {
		r     standinReply
		notes []string
		err   error
	}
	ch := make(chan answer, 1)
	go func() {
		r, notes, err := ask(s)
		ch <- answer{r, notes, err}
	}()
	var a answer
	var pr *progress
	select {
	case a = <-ch:
	case <-time.After(shareVerbWait):
		pr = startProgress("taking the place of " + name)
		pr.step("the deployed one is given the time to finish")
		a = <-ch
	}
	end := func(how string) {
		if pr != nil {
			pr.done(how)
		}
	}
	for _, n := range a.notes {
		info("%s: %s", name, n)
	}
	if a.err != nil {
		var no errStandinUnsupported
		if errors.Is(a.err, errStandinNone) || errors.As(a.err, &no) {
			end("not here")
		} else {
			end("failed")
		}
		return nil, a.err
	}
	s.reply = a.r
	// The pod runs, its listeners may be a moment behind.
	deadline := time.Now().Add(3 * standinHelloWait)
	for {
		err := s.connect()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			end("failed")
			return s, err
		}
		time.Sleep(200 * time.Millisecond)
	}
	end("done")
	standins.Lock()
	standins.order = append(standins.order, s)
	standins.Unlock()
	return s, nil
}

func containsString(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

// sidecarCore: this core holds a --dockerrun container's network. The files
// and the output are the CLI's, which attaches to the stand-in itself.
func sidecarCore() bool { return os.Getenv("PLUG_CORE_SIDECAR") == "1" }

// attachStandins is a --dockerrun's CLI reaching the stand-ins its sidecar
// put in place: for the files of the workload, and for the container's output.
// What has no stand-in is served as before, without a word.
func attachStandins(cfg config, exposes []string) (func(), error) {
	noop := func() {}
	if len(exposes) == 0 {
		return noop, nil
	}
	tr, err := dialSession(cfg)
	if err != nil {
		return nil, err
	}
	var held []*standin
	stop := func() {
		stopSessionLogs()
		for _, s := range held {
			s.close()
		}
		tr.Close()
	}
	seen := map[string]bool{}
	for _, e := range exposes {
		spec, err := parseExpose(e)
		if err != nil || seen[spec.Name] {
			continue
		}
		seen[spec.Name] = true
		s, err := takeStandin(tr, spec.Name, nil, cfg.mountPolicy, (*standin).ask)
		if errors.Is(err, errStandinNone) {
			continue
		}
		if err != nil {
			stop()
			return nil, fmt.Errorf("%s: %w", spec.Name, err)
		}
		s.maintain()
		held = append(held, s)
	}
	if len(held) == 0 {
		tr.Close()
		return noop, nil
	}
	return stop, nil
}
