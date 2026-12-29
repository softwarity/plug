package tunnel

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// resolvingAgent answers the resolve verb from a set of names, until it is
// frozen: from then on a channel that is asked for is never answered, neither
// accepted nor refused, which is what a connection gone silent looks like from
// this side. The TCP connection stays up.
type resolvingAgent struct {
	addr   string
	names  map[string]bool
	frozen atomic.Bool
}

func newResolvingAgent(t *testing.T, names ...string) *resolvingAgent {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	a := &resolvingAgent{addr: ln.Addr().String(), names: map[string]bool{}}
	for _, n := range names {
		a.names[n] = true
	}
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

func (a *resolvingAgent) serve(c net.Conn, cfg *ssh.ServerConfig) {
	sconn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		c.Close()
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if a.frozen.Load() {
			continue // never answered: the opener waits
		}
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.Prohibited, "this agent only answers verbs")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer ch.Close()
			for req := range creqs {
				if req.Type != "exec" {
					req.Reply(false, nil)
					continue
				}
				var p struct{ Command string }
				_ = ssh.Unmarshal(req.Payload, &p)
				req.Reply(true, nil)
				answer := "error: unknown command"
				if name, isResolve := strings.CutPrefix(p.Command, "resolve "); isResolve {
					answer = "nxdomain"
					if a.names[name] {
						answer = "found"
					}
				}
				ch.Write([]byte(answer + "\n"))
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				return
			}
		}()
	}
}

// A tunnel that answers says what the cluster says. One that does not answer
// says so, within the budget, and does not make the next question wait for the
// same silence. Would have caught: "found" returned for a client that is not
// there, for a session that never opens (outside the deadline, so for as long
// as the connection took to die), and past the deadline.
func TestATunnelThatCannotAnswerSaysSoAndQuickly(t *testing.T) {
	saved := resolveBudget
	resolveBudget = 300 * time.Millisecond
	t.Cleanup(func() { resolveBudget = saved })

	// No connection at all.
	if found, ok := (&Transport{}).ResolveInCluster("web"); found || ok {
		t.Fatalf("a transport with no connection vouched for a name: found=%v ok=%v", found, ok)
	}

	agent := newResolvingAgent(t, "web")
	host, port, _ := net.SplitHostPort(agent.addr)
	tr, err := Dial(host, port, "plug", [][]byte{clientKeyPEM(t)}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })

	if found, ok := tr.ResolveInCluster("web"); !found || !ok {
		t.Fatalf("a name of the cluster: found=%v ok=%v", found, ok)
	}
	if found, ok := tr.ResolveInCluster("jira.corp"); found || !ok {
		t.Fatalf("a name the cluster does not have: found=%v ok=%v", found, ok)
	}

	agent.frozen.Store(true)
	start := time.Now()
	found, ok := tr.ResolveInCluster("jira.corp")
	if found || ok {
		t.Fatalf("a tunnel that never answered vouched for a name: found=%v ok=%v", found, ok)
	}
	if took := time.Since(start); took > 5*resolveBudget {
		t.Fatalf("the question waited %v on a silent tunnel, the budget is %v: the opening of the session is outside it", took, resolveBudget)
	}
	// The next question does not pay the budget again behind the same silence.
	start = time.Now()
	if found, ok := tr.ResolveInCluster("nas.lan"); found || ok {
		t.Fatalf("found=%v ok=%v", found, ok)
	}
	if took := time.Since(start); took > resolveBudget/2 {
		t.Fatalf("a second question waited %v behind a connection already known to be silent", took)
	}
}
