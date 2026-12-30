package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// What /agent-state prints of a container's last minutes is what tells a
// restart apart from a death: the exit code and the signal must be on the line.
func TestFormatEvents(t *testing.T) {
	// The shape Docker's /events answers, one JSON document after another.
	stream := `{"Type":"container","Action":"kill","Actor":{"ID":"abc","Attributes":{"image":"x","signal":"15"}},"time":1767052800,"timeNano":1767052800250000000}
{"Type":"container","Action":"die","Actor":{"ID":"abc","Attributes":{"exitCode":"143","image":"x"}},"time":1767052801,"timeNano":1767052801500000000}
{"Type":"container","Action":"start","Actor":{"ID":"abc","Attributes":{"image":"x"}},"time":1767052802,"timeNano":1767052802000000000}
{"Type":"container","Action":"oom","Actor":{"ID":"abc","Attributes":{}},"time":1767052803,"timeNano":1767052803000000000}
`
	got := strings.Split(strings.TrimSpace(formatEvents(strings.NewReader(stream))), "\n")
	want := []string{
		"00:00:00.250 kill signal=15",
		"00:00:01.500 die exitCode=143",
		"00:00:02.000 start",
		"00:00:03.000 oom",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d line(s) %q, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d = %q, want %q", i, got[i], want[i])
		}
	}
	if got := formatEvents(strings.NewReader("")); got != "(nothing)\n" {
		t.Errorf("no event reads %q, want it said", got)
	}
	// A stream cut in the middle of a document keeps what came whole.
	if got := formatEvents(strings.NewReader(stream[:strings.Index(stream, "\n")+20])); got != "00:00:00.250 kill signal=15\n" {
		t.Errorf("a cut stream reads %q", got)
	}
}

func TestFrozenFor(t *testing.T) {
	for asked, want := range map[string]time.Duration{
		"":      30 * time.Second,
		"45s":   45 * time.Second,
		"2m":    2 * time.Minute,
		"2m1s":  30 * time.Second, // longer than a cell may lose an agent for
		"-5s":   30 * time.Second,
		"0s":    30 * time.Second,
		"later": 30 * time.Second,
	} {
		if got := frozenFor(asked); got != want {
			t.Errorf("frozenFor(%q) = %s, want %s", asked, got, want)
		}
	}
}

func TestStripDockerFrames(t *testing.T) {
	frame := func(s string) []byte {
		return append([]byte{1, 0, 0, 0, 0, 0, 0, byte(len(s))}, s...)
	}
	in := append(frame("first line\n"), frame("second\n")...)
	if got := stripDockerFrames(in); got != "first line\nsecond\n" {
		t.Errorf("got %q", got)
	}
	if got := stripDockerFrames(nil); got != "" {
		t.Errorf("nothing reads %q", got)
	}
}

// The unpause is asked until the daemon says the agent runs: an agent left
// frozen is lost to every cell after the one that froze it.
func TestThawAsksUntilTheAgentRuns(t *testing.T) {
	answers := func(codes ...int) (func() (int, error), *int) {
		n := 0
		return func() (int, error) {
			n++
			if n > len(codes) {
				return 500, nil
			}
			if codes[n-1] == 0 {
				return 0, errors.New("the daemon did not answer")
			}
			return codes[n-1], nil
		}, &n
	}
	for _, c := range []struct {
		name  string
		codes []int
		ok    bool
		asked int
	}{
		{"unpaused at once", []int{204}, true, 1},
		{"not paused any more is the same state", []int{409}, true, 1},
		{"a daemon that fails twice, then answers", []int{0, 500, 204}, true, 3},
		{"never acknowledged", []int{0, 0, 0, 0, 0, 0}, false, 5},
	} {
		f, n := answers(c.codes...)
		if got := thaw("res-agent-test", f, time.Millisecond); got != c.ok || *n != c.asked {
			t.Errorf("%s: thawed=%v after %d unpause(s), want %v after %d", c.name, got, *n, c.ok, c.asked)
		}
	}
}
