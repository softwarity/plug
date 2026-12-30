package tunnel

// An agent that keeps its host key says so to the clients it lets in, and a
// client that heard it refuses another key at that address from then on.
//
// Until an agent could keep its key, a client could only pin whatever answered
// again: the key changed at every start, so a changed key was normal, and
// normal is what somebody sitting between the machine and the cluster needs it
// to be. The record is what turns the pin into a check, and only where the
// agent itself said the pin holds.

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func keptLines(t *testing.T, path, addr string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == keptMark && f[1] == addr {
			n++
		}
	}
	return n
}

func TestAKeptHostKeyThatChangedIsRefusedWithoutBeingAsked(t *testing.T) {
	t.Setenv("PLUG_STRICT_HOSTKEY", "")
	path := filepath.Join(t.TempDir(), "known_hosts")
	cb := tofuHostKey(path, testAddr, nil)
	key1, key2 := genHostKey(t), genHostKey(t)
	if err := cb(testAddr, dummyAddr{}, key1); err != nil {
		t.Fatalf("first sight: %v", err)
	}
	tr := &Transport{host: "cluster.example", port: "2222", knownHosts: path}
	tr.markHostKeyKept()
	tr.markHostKeyKept() // said on every connection: recorded once
	if n := keptLines(t, path, testAddr); n != 1 {
		t.Fatalf("the agent keeping its key is recorded %d time(s), want once", n)
	}
	if err := cb(testAddr, dummyAddr{}, key1); err != nil {
		t.Fatalf("the kept key itself must still be accepted: %v", err)
	}

	err := cb(testAddr, dummyAddr{}, key2)
	if err == nil {
		t.Fatal("an agent that keeps its key came back with another one, and it was pinned")
	}
	for _, want := range []string{"keeps its key", testAddr, path, "PLUG_STRICT_HOSTKEY=0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q: %v", want, err)
		}
	}
	if got := pinnedKeys(t, path, testAddr); len(got) != 1 || got[0] != key1.Type()+" "+sshMarshal(key1) {
		t.Fatalf("the refused key was pinned anyway: %v", got)
	}

	// The person's own decision still wins, and the record stays: the agent
	// that answers now says again whether it keeps this one.
	t.Setenv("PLUG_STRICT_HOSTKEY", "0")
	if err := cb(testAddr, dummyAddr{}, key2); err != nil {
		t.Fatalf("PLUG_STRICT_HOSTKEY=0 must pin the new key: %v", err)
	}
	if got := pinnedKeys(t, path, testAddr); len(got) != 1 || got[0] != key2.Type()+" "+sshMarshal(key2) {
		t.Fatalf("the new key was not pinned: %v", got)
	}
	if n := keptLines(t, path, testAddr); n != 1 {
		t.Errorf("the record went with the re-pin (%d line(s))", n)
	}
}

// Said about one agent, it holds for that one: another address in the same
// file is pinned again as it always was.
func TestAKeptHostKeyIsAboutOneAgent(t *testing.T) {
	t.Setenv("PLUG_STRICT_HOSTKEY", "")
	path := filepath.Join(t.TempDir(), "known_hosts")
	const other = "other.example:2222"
	kept, loose := tofuHostKey(path, testAddr, nil), tofuHostKey(path, other, nil)
	if err := kept(testAddr, dummyAddr{}, genHostKey(t)); err != nil {
		t.Fatal(err)
	}
	if err := loose(other, dummyAddr{}, genHostKey(t)); err != nil {
		t.Fatal(err)
	}
	(&Transport{host: "cluster.example", port: "2222", knownHosts: path}).markHostKeyKept()
	if err := loose(other, dummyAddr{}, genHostKey(t)); err != nil {
		t.Fatalf("an agent that said nothing about its key was held to it: %v", err)
	}
	if err := kept(testAddr, dummyAddr{}, genHostKey(t)); err == nil {
		t.Fatal("the agent that keeps its key was pinned again")
	}
}

// End to end: the agent says it once the client is in, the client records it
// beside the pin it made of that very key, and says so once.
func TestAnAgentSayingItKeepsItsKeyIsRecordedBesideThePin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	a := newSessionAgent(t)
	a.kept = true
	host, port, _ := net.SplitHostPort(a.addr)
	said := &noteRecorder{}
	tr, err := DialSession(host, port, "plug", [][]byte{clientKeyPEM(t)}, path, said.logf, Session{ID: "0123456789abcdef"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer tr.Close()
	eventually(t, "the record is written", func() bool {
		data, _ := os.ReadFile(path)
		return hostKeyKept(data, a.addr)
	})
	if got := pinnedKeys(t, path, a.addr); len(got) != 1 {
		t.Fatalf("the pin the record stands beside: %v", got)
	}
	// A second connection hears it again and writes nothing more.
	tr.dropDead(tr.current())
	if _, err := tr.reconnectFrom(nil); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	eventually(t, "the second connection was greeted", func() bool { return a.conns.Load() == 2 })
	if n := keptLines(t, path, a.addr); n != 1 {
		t.Errorf("recorded %d time(s) over two connections", n)
	}
	if n := strings.Count(said.all(), "keeps its host key"); n != 1 {
		t.Errorf("said %d time(s), want once:\n%s", n, said.all())
	}
}

// The refusal where it matters most: a session already running. The agent
// that said it keeps its key is replaced, at the same address, by something
// that answers with another one. The connection does not come back, the pin
// and the record stay as they were, and the day the kept key answers again
// the session reconnects by itself.
func TestAKeptAgentThatComesBackWithAnotherKeyIsNotReconnectedTo(t *testing.T) {
	t.Setenv("PLUG_STRICT_HOSTKEY", "")
	path := filepath.Join(t.TempDir(), "known_hosts")
	a := newSessionAgent(t)
	a.kept = true
	host, port, _ := net.SplitHostPort(a.addr)
	said := &noteRecorder{}
	tr, err := DialSession(host, port, "plug", [][]byte{clientKeyPEM(t)}, path, said.logf, Session{ID: "0123456789abcdef"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer tr.Close()
	eventually(t, "the record is written", func() bool {
		data, _ := os.ReadFile(path)
		return hostKeyKept(data, a.addr)
	})
	pinned := pinnedKeys(t, path, a.addr)

	back := a.rekey(t)
	tr.dropDead(tr.current())
	_, err = tr.reconnectFrom(nil)
	if err == nil {
		t.Fatal("the session reconnected to an agent that answers with another key than the one it keeps")
	}
	if !strings.Contains(err.Error(), "keeps its key") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	if tr.current() != nil {
		t.Error("the transport holds a connection to the agent it refused")
	}
	if got := pinnedKeys(t, path, a.addr); len(got) != 1 || got[0] != pinned[0] {
		t.Errorf("the pin moved: %v, was %v", got, pinned)
	}
	if n := keptLines(t, path, a.addr); n != 1 {
		t.Errorf("the record is there %d time(s) after the refusal", n)
	}

	back()
	if _, err := tr.reconnectFrom(nil); err != nil {
		t.Fatalf("the agent answers with its kept key again and is still refused: %v", err)
	}
}
