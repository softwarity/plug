package agent

// What a client sends before anything it says is trusted: the hello, read by
// the process every session of the cluster goes through. These targets hold
// its decoding to what the protocol promises, a client newer than the agent
// included. As tests they run their seeds; CI also lets the engine look for a
// while (ci.yml, "Fuzz").

import (
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// Any bytes at all: the answer is a payload or an error, never a panic in the
// goroutine that reads every connection's requests.
func FuzzDecodeHelloBytes(f *testing.F) {
	f.Add(ssh.Marshal(helloPayload{ID: runID, Version: "3.2.0", Serves: true}))
	f.Add(ssh.Marshal(struct{ ID, Version string }{runID, "2.29.0"}))
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 200, 1, 2, 3})
	f.Fuzz(func(t *testing.T, b []byte) {
		p, err := decodeHello(b)
		if err != nil && (p != helloPayload{}) {
			t.Fatalf("an unreadable hello still gave %+v", p)
		}
	})
}

// What a client put in comes out, whatever a later client appends after the
// fields this agent knows: a newer plug is a session, not a refusal.
func FuzzDecodeHelloFields(f *testing.F) {
	f.Add(runID, "3.2.0", true, false, []byte{})
	f.Add("", "", false, false, []byte{1, 2, 3})
	f.Add(runID, "9.9.9-hosted", true, true, ssh.Marshal(struct{ Later string }{"field"}))
	f.Fuzz(func(t *testing.T, id, version string, serves, docker bool, later []byte) {
		b := append(ssh.Marshal(helloPayload{ID: id, Version: version, Serves: serves, Docker: docker}), later...)
		p, err := decodeHello(b)
		if err != nil {
			t.Fatalf("a well-formed hello with %d later byte(s) was refused: %v", len(later), err)
		}
		if p.ID != id || p.Version != version || p.Serves != serves || p.Docker != docker {
			t.Fatalf("sent %q %q %v %v, read %+v", id, version, serves, docker, p)
		}
	})
}

// A host's reason and a client's version are printed by somebody else's code,
// in somebody else's terminal: one line, nothing that moves a cursor, and no
// longer than asked (give or take the character that crossed the limit).
func FuzzOneLine(f *testing.F) {
	f.Add("your key was removed", uint8(64))
	f.Add("a\nb\tc\x1b[2Jd", uint8(8))
	f.Add(strings.Repeat("é", 300), uint8(10))
	f.Fuzz(func(t *testing.T, s string, n uint8) {
		limit := int(n) + 1
		out := oneLine(s, limit)
		for _, c := range out {
			if c < ' ' || c == 0x7f {
				t.Fatalf("control character %U in %q, from %q", c, out, s)
			}
		}
		if len(out) > limit+utf8.UTFMax {
			t.Fatalf("%d bytes for a limit of %d, from %q", len(out), limit, s)
		}
	})
}
