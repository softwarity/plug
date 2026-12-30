package agent

// The session protocol, held to the bytes both sides are held to: see
// wire/session.txt at the root of the repository, and the same test on the
// other side.

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

type wireMessage struct {
	name    string
	payload []byte
}

func readWire(t *testing.T) map[string]wireMessage {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "wire", "session.txt"))
	if err != nil {
		t.Fatalf("the protocol both sides are held to: %v", err)
	}
	defer f.Close()
	out := map[string]wireMessage{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		p := strings.Split(line, "\t")
		if len(p) != 3 {
			t.Fatalf("not a message: %q", line)
		}
		m := wireMessage{name: p[0]}
		if p[2] != "-" {
			if m.payload, err = hex.DecodeString(p[2]); err != nil {
				t.Fatalf("%s: %v", p[1], err)
			}
		}
		out[p[1]] = m
	}
	return out
}

func TestThisSideSpeaksTheSessionProtocolAsWritten(t *testing.T) {
	w := readWire(t)
	for what, name := range map[string]string{"hello": sessionHelloRequest, "hello-answer": sessionHelloRequest, "closed": sessionClosedRequest, "bye": sessionByeRequest, "kept": hostKeyKeptRequest} {
		if w[what].name != name {
			t.Errorf("%s travels as %q here and as %q in wire/session.txt", what, name, w[what].name)
		}
	}
	// What the agent reads: today's hello, and the one a plug from before
	// Serves and Docker sends.
	p, err := decodeHello(w["hello"].payload)
	if err != nil || p != (helloPayload{ID: "0123456789abcdef", Version: "3.2.0", Serves: true}) {
		t.Errorf("the hello read as %+v (%v)", p, err)
	}
	p, err = decodeHello(w["hello-2.29"].payload)
	if err != nil || p != (helloPayload{ID: "0123456789abcdef", Version: "2.29.0"}) {
		t.Errorf("the hello of a plug 2.29 read as %+v (%v)", p, err)
	}
	// What the agent writes.
	if got := (&sshServer{version: "3.2.0"}).helloAnswer(); !bytes.Equal(got, w["hello-answer"].payload) {
		t.Errorf("the agent answers a hello with\n  %x\nand the protocol says\n  %x", got, w["hello-answer"].payload)
	}
	if got := ssh.Marshal(closedPayload{"your key was removed"}); !bytes.Equal(got, w["closed"].payload) {
		t.Errorf("the agent closes a session with\n  %x\nand the protocol says\n  %x", got, w["closed"].payload)
	}
	// The two that carry nothing: what the agent sends as "kept" is asserted
	// where it is sent (heard, in sessions_test.go).
	if w["bye"].payload != nil || w["kept"].payload != nil {
		t.Error("bye and kept carry no payload")
	}
	// A later plug may say more after what this agent knows, and is still read.
	more := append(append([]byte{}, w["hello"].payload...), 0, 0, 0, 3, 'n', 'e', 'w')
	if p, err := decodeHello(more); err != nil || p != (helloPayload{ID: "0123456789abcdef", Version: "3.2.0", Serves: true}) {
		t.Errorf("a hello with a later field read as %+v (%v)", p, err)
	}
}
