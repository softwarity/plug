package tunnel

// The agent says which version it is when it answers a hello, and that is the
// only place a transport learns it. It used to open a session channel and run
// a version verb on every connection, four or five of them for one run, and no
// agent ever answered that verb on the tunnel account.

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func dialNoted(t *testing.T, a *sessionAgent, s Session) (*Transport, func() string) {
	t.Helper()
	var mu sync.Mutex
	var said []string
	host, port, _ := net.SplitHostPort(a.addr)
	tr, err := DialSession(host, port, "plug", [][]byte{clientKeyPEM(t)}, "", func(format string, args ...any) {
		mu.Lock()
		said = append(said, fmt.Sprintf(format, args...))
		mu.Unlock()
	}, s)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { tr.Close() })
	return tr, func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(said, "\n")
	}
}

func knownVersion(tr *Transport) string {
	v, _ := tr.agentVer.Load().(string)
	return v
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func TestTheHelloTellsTheAgentsVersionAndNothingIsAsked(t *testing.T) {
	a := newSessionAgent(t)
	a.version = "3.2.0"
	tr, _ := dialNoted(t, a, Session{ID: "0123456789abcdef", Version: "3.2.0"})
	eventually(t, "the transport knows the version the hello carried", func() bool { return knownVersion(tr) == "3.2.0" })
	time.Sleep(100 * time.Millisecond) // long enough for a verb to have been sent, were one sent
	if n := a.asked.Load(); n != 0 {
		t.Errorf("the agent said its version with the hello and %d channel(s) were still opened to ask it", n)
	}
}

// An agent from before the answer carried it is not asked either: it has no
// verb that would say it, and the question cost it a process per connection.
func TestAnAgentThatDoesNotSayItsVersionIsNotAsked(t *testing.T) {
	a := newSessionAgent(t)
	tr, said := dialNoted(t, a, Session{ID: "0123456789abcdef", Version: "3.2.0"})
	tr.dropDead(tr.current())
	if _, err := tr.reconnectFrom(nil); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	time.Sleep(100 * time.Millisecond) // long enough for a verb to have been sent, were one sent
	if n := a.asked.Load(); n != 0 {
		t.Errorf("%d channel(s) opened to ask an agent that has nothing to answer", n)
	}
	if v := knownVersion(tr); v != "" {
		t.Errorf("the transport believes the agent is v%s, and nothing said so", v)
	}
	if strings.Contains(said(), "the agent moved") {
		t.Errorf("a move was announced for an agent that never said a version: %s", said())
	}
}

// What the question was for: an agent redeployed under a live session is a
// newer agent than the core this session runs, and that is said.
func TestAnAgentThatMovedIsSaidOnTheReconnect(t *testing.T) {
	a := newSessionAgent(t)
	a.version = "3.2.0"
	tr, said := dialNoted(t, a, Session{ID: "0123456789abcdef", Version: "3.2.0"})
	eventually(t, "the first version is known", func() bool { return knownVersion(tr) == "3.2.0" })

	a.mu.Lock()
	a.version = "3.3.0"
	a.mu.Unlock()
	tr.dropDead(tr.current())
	if _, err := tr.reconnectFrom(nil); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	eventually(t, "the move is said", func() bool { return strings.Contains(said(), "the agent moved from v3.2.0 to v3.3.0") })
	if n := a.asked.Load(); n != 0 {
		t.Errorf("%d channel(s) opened across a reconnect whose hello said the version", n)
	}

	// A run holds two connections to its agent, and both come back: the move
	// is said once, by whichever sees it first.
	a.mu.Lock()
	a.version = "3.2.0"
	a.mu.Unlock()
	host, port, _ := net.SplitHostPort(a.addr)
	second := &Transport{host: host, port: port}
	var again []string
	second.logf = func(format string, args ...any) { again = append(again, fmt.Sprintf(format, args...)) }
	second.agentVersionIs("3.2.0")
	second.agentVersionIs("3.3.0")
	if len(again) != 0 {
		t.Errorf("the same move of the same agent was said a second time: %q", again)
	}
	second.agentVersionIs("3.4.0")
	if len(again) != 1 || !strings.Contains(again[0], "from v3.3.0 to v3.4.0") {
		t.Errorf("a later move was not said: %q", again)
	}
}
