package tunnel

// The session a run presents to the agent, and the notice that ends it.
//
// A run opens several connections to the agent (the datapath where it holds
// one, the -s transport, the mounts', a --env-of's); each says which run it
// belongs to right after the handshake, so the agent, and a gateway behind it,
// see one session per run. The agent can then end that session on purpose: a
// gateway's administrator closing it, a key withdrawn, a member revoked. It
// says so first (closedRequest), because a connection that merely drops is a
// network blip to this package, which reconnects and re-arms everything: a
// session ended without a word would be back within seconds.
//
// Once told, a transport never dials again, and its holder hears it once
// (OnSessionClosed). The agent also remembers the session for a few minutes and
// refuses its hello with the same reason, so a transport that missed the
// notice, reconnecting, learns it there instead of being let back in.
//
// The agent's side is agent/sessions.go; the request names are shared.

import (
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	helloRequest  = "plug-session@softwarity.io"
	byeRequest    = "plug-bye@softwarity.io"
	closedRequest = "plug-closed@softwarity.io"
	// agent -> client, once it let this client in: its host key is the same at
	// every start. Recorded beside the pin (markHostKeyKept), after which
	// another key at this address is refused instead of pinned.
	keptRequest = "plug-hostkey-kept@softwarity.io"
)

// helloTimeout bounds the hello: an agent too old to know it answers false at
// once, so waiting longer than a round-trip only ever waits on a dead path.
const helloTimeout = 10 * time.Second

// Session is the run a transport belongs to. The zero value is no session: the
// connection presents nothing, as the shared datapath daemon's do.
type Session struct {
	ID      string // the same on every connection of the run
	Version string // plug's version, which the gateway lists beside the session
	Serves  bool   // the run serves names (-s), not only reaches the cluster (-c)
	Docker  bool   // the run holds a container's network (--dockerrun)
}

// ClosedError is the agent ending this session on purpose, with its reason. It
// is final: the transport does not reconnect, whatever the error path that
// reports it.
type ClosedError struct {
	Addr   string
	Reason string
}

func (e *ClosedError) Error() string {
	return fmt.Sprintf("%s closed this session: %s", e.Addr, e.Reason)
}

// SessionClosed reports the agent ending this transport's session, nil while it
// has not.
func (t *Transport) SessionClosed() error {
	if ce := t.closedBy.Load(); ce != nil {
		return ce
	}
	return nil
}

// OnSessionClosed registers f, called once, in its own goroutine, when the
// agent ends this transport's session. Registered after the fact, f is called
// at once.
func (t *Transport) OnSessionClosed(f func(error)) {
	t.mu.Lock()
	if ce := t.closedBy.Load(); ce != nil {
		t.mu.Unlock()
		go f(ce)
		return
	}
	t.onClosed = append(t.onClosed, f)
	t.mu.Unlock()
}

// markClosed records the agent's notice, once, and tells whoever registered.
func (t *Transport) markClosed(reason string) *ClosedError {
	ce := &ClosedError{Addr: t.host + ":" + t.port, Reason: reason}
	t.mu.Lock()
	if !t.closedBy.CompareAndSwap(nil, ce) {
		ce = t.closedBy.Load()
		t.mu.Unlock()
		return ce
	}
	fs := t.onClosed
	t.onClosed = nil
	t.mu.Unlock()
	for _, f := range fs {
		go f(ce)
	}
	return ce
}

// serverRequest takes the agent's own global requests off the connection
// before x/crypto, which refuses every one of them. Reports whether it took r.
func (t *Transport) serverRequest(r *ssh.Request) bool {
	if r.Type == keptRequest {
		if r.WantReply {
			_ = r.Reply(true, nil)
		}
		// Off this loop, which carries the notices: the record is a file.
		go t.markHostKeyKept()
		return true
	}
	if r.Type != closedRequest {
		return false
	}
	if r.WantReply {
		_ = r.Reply(true, nil)
	}
	t.markClosed(closedNotice(r.Payload))
	return true
}

// The three payloads of the session protocol as this side writes and reads
// them. Named, and held to the bytes in wire/session.txt by a test, as the
// agent's are (agent/sessions.go): the two sides are two modules that share no
// code, and nothing else says they still mean the same thing.

// helloBytes is the hello of a run: {ID, Version, Serves, Docker}.
func helloBytes(s Session) []byte {
	return ssh.Marshal(struct {
		ID, Version    string
		Serves, Docker bool
	}{s.ID, s.Version, s.Serves, s.Docker})
}

// helloAnswerVersion is the version an agent said with its yes, "" from one
// that says none (no payload, or an empty version).
func helloAnswerVersion(payload []byte) string {
	// Rest: what a later agent says after the version is skipped, not an
	// error. ssh.Unmarshal refuses bytes it has no field for.
	var p struct {
		Version string
		Rest    []byte `ssh:"rest"`
	}
	if len(payload) == 0 || ssh.Unmarshal(payload, &p) != nil {
		return ""
	}
	return printable(p.Version)
}

// closedReason is why the agent refused a hello, "" when it gave no reason:
// a no that says nothing is an agent that does not know the request, not a
// session it closed.
func closedReason(payload []byte) string {
	var p struct {
		Reason string
		Rest   []byte `ssh:"rest"`
	}
	if len(payload) == 0 || ssh.Unmarshal(payload, &p) != nil {
		return ""
	}
	return printable(p.Reason)
}

// closedNotice is the reason carried by the agent's notice that it ended the
// session. The notice itself is the fact, whatever it carries: one with no
// reason, or one this plug cannot read, still closes, in the agent's name.
func closedNotice(payload []byte) string {
	return oneLine(closedReason(payload))
}

// filterRequests hands handle every global request the agent sends, and passes
// on to x/crypto only the ones it did not take.
func filterRequests(in <-chan *ssh.Request, handle func(*ssh.Request) bool) <-chan *ssh.Request {
	out := make(chan *ssh.Request)
	go func() {
		defer close(out)
		for r := range in {
			if !handle(r) {
				out <- r
			}
		}
	}()
	return out
}

// hello presents the session on a fresh client. It returns the reason when the
// agent refuses it as closed; an agent that does not know sessions answers
// false with nothing, which is not a refusal.
//
// An agent of 2.29.0 knows sessions but reads only the ID and the version, and
// answers a longer hello as one it cannot read: false with nothing. That answer
// gets the short hello once more, so the run stays a session there, unsaid what
// it does.
//
// An agent that answers yes says which version it is in the same breath
// (agentVersion, "" from one that does not): the transport used to open a
// session channel and run a verb on every connection to learn it.
func hello(cl *ssh.Client, s Session, timeout time.Duration) (agentVersion, closed string, err error) {
	type answer struct {
		ok      bool
		payload []byte
		err     error
	}
	res := make(chan answer, 1)
	go func() {
		ok, payload, err := cl.SendRequest(helloRequest, true, helloBytes(s))
		if err == nil && !ok && len(payload) == 0 {
			ok, payload, err = cl.SendRequest(helloRequest, true, ssh.Marshal(struct{ ID, Version string }{s.ID, s.Version}))
		}
		res <- answer{ok, payload, err}
	}()
	select {
	case a := <-res:
		if a.err != nil {
			return "", "", a.err
		}
		if a.ok {
			return helloAnswerVersion(a.payload), "", nil
		}
		return "", closedReason(a.payload), nil
	case <-time.After(timeout):
		return "", "", fmt.Errorf("the agent did not answer the session hello within %s", timeout)
	}
}

// sayBye tells the agent this connection is closed on purpose, so the session
// reads as ended rather than dropped. Answered, so the close that follows does
// not overtake it. Bounded: a dead connection is about to be closed anyway,
// and must not hold the close.
func sayBye(cl *ssh.Client) {
	done := make(chan struct{})
	go func() {
		_, _, _ = cl.SendRequest(byeRequest, true, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
}

// oneLine keeps an agent's words printable on one line, and says something
// when the agent said nothing: they reach a terminal as the reason a session
// ended.
func oneLine(s string) string {
	if s = printable(s); s == "" {
		s = "closed by the cluster"
	}
	return s
}

// printable is s on one line, without what a terminal would act on, and cut
// to a length a line can hold.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case r < ' ' || r == 0x7f:
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}
