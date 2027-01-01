//go:build darwin

package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// The installed plug holds root's privilege and is told nothing: it is not
// even asked whether a daemon runs.
func TestAPlugThatHoldsRootIsNotRefusedItsDatapath(t *testing.T) {
	asked := 0
	msg := datapathRefusal(0, filepath.Join(t.TempDir(), "plug"), func() bool { asked++; return true })
	if msg != "" {
		t.Fatalf("a plug running as root was refused: %q", msg)
	}
	if asked != 0 {
		t.Fatalf("the daemon was probed %d time(s) for a plug that is not refused", asked)
	}
}

// A build, or a copy out of its place, is not setuid root. It says so, names
// itself, and names the way out, in the two states it can find: a daemon it
// cannot join, and none it could start.
func TestAPlugWithoutRootSaysWhyItHasNoSession(t *testing.T) {
	self := filepath.Join(t.TempDir(), "plug")
	for _, c := range []struct {
		name  string
		alive bool
		says  string
		never string
	}{
		{"a daemon runs", true, "a plug daemon is running", "cannot start the plug daemon"},
		{"no daemon runs", false, "cannot start the plug daemon", "is running"},
	} {
		t.Run(c.name, func(t *testing.T) {
			msg := datapathRefusal(501, self, func() bool { return c.alive })
			for _, want := range []string{c.says, self, "root's privilege", "install one-liner"} {
				if !strings.Contains(msg, want) {
					t.Errorf("the refusal does not say %q:\n%s", want, msg)
				}
			}
			if strings.Contains(msg, c.never) {
				t.Errorf("the refusal says %q, which is the other state:\n%s", c.never, msg)
			}
		})
	}
}

// The refusal names the plug that was launched. A core a launcher ran out of
// the store is not that plug, and one that cannot name itself does not guess.
func TestTheRefusalNamesThePlugThatWasLaunched(t *testing.T) {
	self := filepath.Join(t.TempDir(), "plug")
	here := func() (string, error) { return self, nil }
	if got := launchedBinary(false, here); got != self {
		t.Errorf("a plug launched by hand is named %q, not by its path %q", got, self)
	}
	if got := launchedBinary(true, here); strings.Contains(got, self) {
		t.Errorf("a core run out of the store was named as the plug that was launched: %q", got)
	}
	if got := launchedBinary(false, func() (string, error) { return "", errors.New("no path") }); got == "" {
		t.Error("a plug that cannot read its own path is named by nothing")
	}
}
