//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A link whose target is gone is still a `plug` on the PATH: it goes too.
func TestUninstallRemovesALinkWhoseTargetIsGone(t *testing.T) {
	r := newUninstallRun(t)
	link := filepath.Join(filepath.Dir(r.binB), "plug-link")
	if err := os.Symlink(filepath.Join(r.home, "nowhere"), link); err != nil {
		t.Fatal(err)
	}
	r.t.binaries = append(r.t.binaries, link)
	out := captureStderr(t)
	complete := runUninstall(r.t, r.s, false)
	if !complete || !contains(lines(out()), "removed "+link) {
		t.Errorf("complete=%v", complete)
	}
	gone(t, link)
}

// The unix steps: the running binary is unlinked like any other, and the
// installer left nothing outside the home, the bin directory and the store.
func TestTheUnixStepsRemoveABinaryAndLeaveNoTrace(t *testing.T) {
	f := filepath.Join(t.TempDir(), "plug")
	if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := removeOwnBinary(f); err != nil {
		t.Fatal(err)
	}
	gone(t, f)
	if !installTraces()() {
		t.Error("the installer's traces are reported as left behind where it leaves none")
	}
}

// unremovableStore is a store no removal can succeed on, for any user, root
// included: a name no system call accepts.
func unremovableStore(t *testing.T, store string) string {
	t.Helper()
	return filepath.Join(filepath.Dir(store), "ver\x00sions")
}
