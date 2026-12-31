package tunnel

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// verbAgent answers exec requests the way the agent's forced command does:
// "info" at once, and nothing at all to anything else, with the channel left
// open, which is a verb that hangs behind a connection that is fine.
func verbAgent(t *testing.T) string {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return &ssh.Permissions{}, nil
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				sconn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					c.Close()
					return
				}
				defer sconn.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.Prohibited, "sessions only")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go func() {
						for r := range creqs {
							var p struct{ Command string }
							if r.Type != "exec" || ssh.Unmarshal(r.Payload, &p) != nil {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							if p.Command == "info" {
								_, _ = ch.Write([]byte("version=9.9.9\n"))
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								_ = ch.Close()
							}
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// A verb the agent never answers used to hold whatever asked it for as long as
// the connection lived. It now ends on its own, says which verb and not what
// came with it, and leaves the connection to the verbs that follow.
func TestAVerbTheAgentNeverAnswersEndsOnItsOwn(t *testing.T) {
	saved := execCeiling
	execCeiling = 300 * time.Millisecond
	t.Cleanup(func() { execCeiling = saved })
	host, port, _ := net.SplitHostPort(verbAgent(t))
	tr, err := Dial(host, port, "plug", [][]byte{clientKeyPEM(t)}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	if got, err := tr.Exec("info"); err != nil || got != "version=9.9.9" {
		t.Fatalf("a verb that answers: %q, %v", got, err)
	}
	began := time.Now()
	// Asked aside: without its ceiling the verb waits for good, and the test
	// with it.
	asked := make(chan error, 1)
	go func() {
		_, err := tr.Exec("mount-volume geo /data 40002 plug-11112222 s3cr3t-credential")
		asked <- err
	}()
	select {
	case err = <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("a verb the agent never answers is still waited for")
	}
	if err == nil {
		t.Fatal("a verb that never answered was reported as answered")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("gave up after %s, the ceiling was %s", took, execCeiling)
	}
	if msg := err.Error(); !strings.Contains(msg, `"mount-volume"`) || strings.Contains(msg, "s3cr3t") || strings.Contains(msg, "geo") {
		t.Errorf("said %q, want the verb named and nothing of what came with it", msg)
	}
	if got, err := tr.Exec("info"); err != nil || got != "version=9.9.9" {
		t.Errorf("the next verb on the same connection: %q, %v", got, err)
	}
}
