package tunnel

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
)

type wireMessage struct {
	name    string
	payload []byte
}

func readWire(t *testing.T) map[string]wireMessage {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "..", "wire", "session.txt"))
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
	for what, name := range map[string]string{"hello": helloRequest, "hello-answer": helloRequest, "closed": closedRequest, "bye": byeRequest, "kept": keptRequest} {
		if w[what].name != name {
			t.Errorf("%s travels as %q here and as %q in wire/session.txt", what, name, w[what].name)
		}
	}
	// What plug writes.
	if got := helloBytes(Session{ID: "0123456789abcdef", Version: "3.2.0", Serves: true}); !bytes.Equal(got, w["hello"].payload) {
		t.Errorf("the hello plug sends is\n  %x\nand the protocol says\n  %x", got, w["hello"].payload)
	}
	// What plug reads.
	if got := helloAnswerVersion(w["hello-answer"].payload); got != "3.2.0" {
		t.Errorf("the agent's version read from its answer: %q", got)
	}
	if got := closedReason(w["closed"].payload); got != "your key was removed" {
		t.Errorf("the reason read from a closed notice: %q", got)
	}
	// A later agent may say more after what this plug knows, and is still read.
	more := append(append([]byte{}, w["hello-answer"].payload...), 0, 0, 0, 3, 'n', 'e', 'w')
	if got := helloAnswerVersion(more); got != "3.2.0" {
		t.Errorf("an answer with a later field was read as %q, want the version it starts with", got)
	}
	more = append(append([]byte{}, w["closed"].payload...), 1)
	if got := closedReason(more); got != "your key was removed" {
		t.Errorf("a closed notice with a later field was read as %q, want the reason it starts with", got)
	}
	if got := closedNotice(more); got != "your key was removed" {
		t.Errorf("the notice with a later field was read as %q", got)
	}
	// What says nothing. A notice still closes, in the agent's name; a no to
	// a hello is then not a refusal, and a yes carries no version.
	for _, nothing := range [][]byte{nil, {}, {0, 0, 0, 0}, {0xff}} {
		if got := closedNotice(nothing); got != "closed by the cluster" {
			t.Errorf("a notice carrying %x reads %q", nothing, got)
		}
		if got := closedReason(nothing); got != "" {
			t.Errorf("a no carrying %x is read as the refusal %q", nothing, got)
		}
		if got := helloAnswerVersion(nothing); got != "" {
			t.Errorf("a yes carrying %x is read as version %q", nothing, got)
		}
	}
	if w["bye"].payload != nil || w["kept"].payload != nil {
		t.Error("bye and kept carry no payload")
	}
}
