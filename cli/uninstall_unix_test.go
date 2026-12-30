//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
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

// What uninstall checks before it deletes as root is the user's config tree
// and the DIRECTORY the binary sits in, never the binary: the installer hands
// that one to root on macOS, and a guard on it refused every uninstall there.
// The shape of that refusal is shown here with a uid that is not the file's
// owner, which is what root is to a user's file and the user to root's.
func TestUninstallGuardsWhereTheBinarySitsNotTheBinary(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(bin, "plug")
	if err := os.WriteFile(helper, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	guarded := uninstallGuarded(home)
	for _, g := range guarded {
		if g == helper || strings.HasSuffix(g, string(filepath.Separator)+"plug") {
			t.Errorf("the binary itself is guarded (%s): on macOS it belongs to root, and the guard refuses the uninstall", g)
		}
		if err := pathOwnedBy(g, os.Getuid()); err != nil {
			t.Errorf("a directory of the user's own is refused: %v", err)
		}
	}
	if !contains(guarded, bin) || !contains(guarded, filepath.Join(home, ".plug")) {
		t.Errorf("guarded = %q, want the config tree and the binary's directory", guarded)
	}
	// The refusal the binary used to meet: a file whose owner is not the
	// account plug acts for.
	if err := pathOwnedBy(helper, os.Getuid()+1); err == nil {
		t.Error("a file owned by another uid passes the guard: the test no longer shows the refusal it is about")
	}
	// And what the directory guard is there for: a bin directory that leads
	// out of the user's tree.
	elsewhere := t.TempDir()
	forged := t.TempDir()
	if err := os.MkdirAll(filepath.Join(forged, ".local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(forged, ".local", "bin")); err != nil {
		t.Fatal(err)
	}
	if err := pathOwnedBy(uninstallGuarded(forged)[1], os.Getuid()+1); err == nil {
		t.Error("a bin directory that lands in a tree owned by another uid passes the guard")
	}
}
