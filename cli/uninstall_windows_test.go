//go:build windows

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows/registry"
)

// removeSelfEnv turns a copy of this test binary into "a plug that removes
// itself": what `plug uninstall` does to the binary running it cannot be
// done to the test binary proper, which other tests re-run by its path.
const removeSelfEnv = "PLUG_TEST_REMOVE_SELF"

func init() {
	if os.Getenv(removeSelfEnv) == "" {
		return
	}
	self, err := os.Executable()
	if err == nil {
		if r, rerr := filepath.EvalSymlinks(self); rerr == nil {
			self = r
		}
		err = removeOwnBinary(self)
	}
	fmt.Printf("pid=%d err=%v\n", os.Getpid(), err)
	os.Exit(0)
}

// unremovableStore is a store whose removal fails: a file in it is held open,
// and Windows deletes no file that is open without the share-delete right.
func unremovableStore(t *testing.T, store string) string {
	t.Helper()
	f, err := os.Open(filepath.Join(store, "3.1.0", "plug"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return store
}

// The one refusal: a service is installed and this shell is not elevated.
func TestUninstallAsksForElevationOnlyWhenAServiceIsThere(t *testing.T) {
	for _, c := range []struct {
		installed, elevated, refuses bool
	}{
		{false, false, false}, // installed without admin: all of it is the user's own
		{false, true, false},
		{true, true, false},
		{true, false, true},
	} {
		got := uninstallNeedsWith(c.installed, c.elevated)
		if (got != "") != c.refuses {
			t.Errorf("service=%v elevated=%v: %q", c.installed, c.elevated, got)
		}
		if c.refuses && (!strings.Contains(got, "plug uninstall") || !strings.Contains(got, "Nothing was removed")) {
			t.Errorf("the refusal does not say what to run, or that nothing changed: %q", got)
		}
	}
}

// The binary running the command: Windows will not delete it, so it is moved
// out of its directory, which can then go, and deleted once the process has
// ended. Run for real, by a copy of this test binary under the installer's
// directory name.
func TestTheRunningBinaryLeavesItsDirectoryAndIsDeletedAfterwards(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "Programs", "plug")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "plug.exe")
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(exe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		src.Close()
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	src.Close()
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), removeSelfEnv+"=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the copy did not run: %v (%s)", err, out)
	}
	var pid int
	var said string
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		if n, _ := fmt.Sscanf(sc.Text(), "pid=%d err=%s", &pid, &said); n == 2 {
			break
		}
	}
	if pid == 0 || said != "<nil>" {
		t.Fatalf("the copy could not remove itself: %q", out)
	}
	if _, err := os.Stat(exe); err == nil {
		t.Errorf("%s is still in its directory", exe)
	}
	if err := os.Remove(dir); err != nil {
		t.Errorf("the directory it ran from cannot be removed once it has left: %v", err)
	}
	aside := filepath.Join(os.TempDir(), fmt.Sprintf("plug-uninstalled-%d.exe", pid))
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(aside); err != nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Errorf("%s was not deleted after the process ended", aside)
}

// Any other binary is simply removed, and one that is locked by ANOTHER
// process is reported, not moved: only the running one is this command's to
// move aside.
func TestRemoveOwnBinaryOnAnotherFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "plug.exe")
	if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := removeOwnBinary(f); err != nil {
		t.Fatal(err)
	}
	gone(t, f)

	held := filepath.Join(t.TempDir(), "plug.exe")
	if err := os.WriteFile(held, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	h, err := os.Open(held)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if err := removeOwnBinary(held); err == nil {
		t.Error("a file held open by someone else is reported as removed")
	}
	kept(t, held)
}

// What the installer put beside the binary and in the shared directory goes;
// the directory goes when it is plug's own and holds nothing else.
func TestInstallTracesAreRemoved(t *testing.T) {
	setup := func(t *testing.T, name string, extra ...string) (dir, shared string) {
		root := t.TempDir()
		dir = filepath.Join(root, "Programs", name)
		shared = filepath.Join(root, "ProgramData", "plug")
		for _, f := range append([]string{filepath.Join(dir, "wintun.dll"), filepath.Join(dir, "plug.exe.old"), filepath.Join(shared, "service.log")}, extra...) {
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir, shared
	}
	t.Run("the installer's own directory", func(t *testing.T) {
		dir, shared := setup(t, "plug")
		var unpathed []string
		out := captureStderr(t)
		ok := removeInstallTraces(dir, shared, func(d string) bool { unpathed = append(unpathed, d); return true })
		said := lines(out())
		if !ok {
			t.Errorf("reported as incomplete: %q", said)
		}
		gone(t, dir, shared)
		if len(unpathed) != 1 || unpathed[0] != dir {
			t.Errorf("the PATH was asked to lose %q, want %s", unpathed, dir)
		}
		for _, want := range []string{"removed " + filepath.Join(dir, "wintun.dll"), "removed " + dir, "removed " + shared} {
			if !contains(said, want) {
				t.Errorf("did not say %q: %q", want, said)
			}
		}
	})
	t.Run("a directory holding someone else's files stays, and is named", func(t *testing.T) {
		dir, shared := setup(t, "plug")
		theirs := filepath.Join(dir, "notes.txt")
		if err := os.WriteFile(theirs, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		out := captureStderr(t)
		ok := removeInstallTraces(dir, shared, func(string) bool { return true })
		said := lines(out())
		if !ok {
			t.Errorf("their files are not a failure of ours: %q", said)
		}
		kept(t, theirs)
		gone(t, filepath.Join(dir, "wintun.dll"), shared)
		if !contains(said, "left "+dir+" in place: it holds files plug did not put there") {
			t.Errorf("said %q", said)
		}
	})
	t.Run("a directory that is not plug's own is never removed", func(t *testing.T) {
		dir, shared := setup(t, "tools")
		defer captureStderr(t)()
		if !removeInstallTraces(dir, shared, func(string) bool { return true }) {
			t.Error("reported as incomplete")
		}
		kept(t, dir)
		gone(t, filepath.Join(dir, "wintun.dll"))
	})
	t.Run("a PATH that keeps the entry makes the run incomplete", func(t *testing.T) {
		dir, shared := setup(t, "plug")
		defer captureStderr(t)()
		if removeInstallTraces(dir, shared, func(string) bool { return false }) {
			t.Error("reported as complete")
		}
	})
}

// A file the stopped service still holds for a moment is removed once it lets
// go, and one that is never let go of is reported when the wait runs out.
func TestAFileStillHeldIsRemovedOnceReleased(t *testing.T) {
	saved := releaseWait
	t.Cleanup(func() { releaseWait = saved })

	f := filepath.Join(t.TempDir(), "wintun.dll")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := os.Open(f)
	if err != nil {
		t.Fatal(err)
	}
	releaseWait = 10 * time.Second
	go func() {
		time.Sleep(600 * time.Millisecond)
		h.Close()
	}()
	if err := removeReleased(f); err != nil {
		t.Errorf("released after 600ms, and still reported: %v", err)
	}
	gone(t, f)

	held := filepath.Join(t.TempDir(), "wintun.dll")
	if err := os.WriteFile(held, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	h2, err := os.Open(held)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	releaseWait = 400 * time.Millisecond
	start := time.Now()
	if err := removeReleased(held); err == nil {
		t.Error("a file never released is reported as removed")
	}
	if waited := time.Since(start); waited < 300*time.Millisecond || waited > 5*time.Second {
		t.Errorf("waited %s for a 400ms bound", waited)
	}
	if err := removeReleased(filepath.Join(t.TempDir(), "never-there")); err == nil {
		t.Error("an absent file is reported as removed")
	}
}

// The PATH value, edited in a registry key of the test's own: plug's entry
// goes, the others and the value's type stay, and a value left empty is
// deleted.
func TestTheUserPathLosesPlugsEntryAndNothingElse(t *testing.T) {
	const dir = `C:\Users\me\AppData\Local\Programs\plug`
	keyPath := fmt.Sprintf(`Software\plug-test-%d`, os.Getpid())
	k, _, err := registry.CreateKey(registry.CURRENT_USER, keyPath, registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		k.Close()
		_ = registry.DeleteKey(registry.CURRENT_USER, keyPath)
	})
	defer captureStderr(t)()

	if err := k.SetExpandStringValue("Path", `%USERPROFILE%\bin;`+dir+`;C:\b`); err != nil {
		t.Fatal(err)
	}
	if !removeFromPathValue(registry.CURRENT_USER, keyPath, "Path", dir) {
		t.Fatal("the edit failed")
	}
	got, typ, err := k.GetStringValue("Path")
	if err != nil || got != `%USERPROFILE%\bin;C:\b` || typ != registry.EXPAND_SZ {
		t.Errorf("Path = %q (type %d, %v); want the other entries, still to be expanded", got, typ, err)
	}

	if err := k.SetStringValue("Plain", `C:\a;`+dir); err != nil {
		t.Fatal(err)
	}
	if !removeFromPathValue(registry.CURRENT_USER, keyPath, "Plain", dir) {
		t.Fatal("the edit failed")
	}
	if got, typ, err := k.GetStringValue("Plain"); err != nil || got != `C:\a` || typ != registry.SZ {
		t.Errorf("Plain = %q (type %d, %v)", got, typ, err)
	}

	// The only entry: the value goes, as for a user who never had a PATH.
	if err := k.SetStringValue("Only", dir); err != nil {
		t.Fatal(err)
	}
	if !removeFromPathValue(registry.CURRENT_USER, keyPath, "Only", dir) {
		t.Fatal("the edit failed")
	}
	if _, _, err := k.GetStringValue("Only"); err != registry.ErrNotExist {
		t.Errorf("a value left empty is still there (%v)", err)
	}

	// Not in it: nothing is written.
	if err := k.SetExpandStringValue("Other", `C:\a;C:\b`); err != nil {
		t.Fatal(err)
	}
	if !removeFromPathValue(registry.CURRENT_USER, keyPath, "Other", dir) {
		t.Fatal("reported as a failure")
	}
	if got, typ, _ := k.GetStringValue("Other"); got != `C:\a;C:\b` || typ != registry.EXPAND_SZ {
		t.Errorf("Other = %q (type %d)", got, typ)
	}

	// No value, no key: nothing of ours is there, and nothing is created.
	if !removeFromPathValue(registry.CURRENT_USER, keyPath, "Absent", dir) || !removeFromPathValue(registry.CURRENT_USER, keyPath+`\nowhere`, "Path", dir) {
		t.Error("an absent value or key is reported as a failure")
	}
	if _, _, err := k.GetStringValue("Absent"); err != registry.ErrNotExist {
		t.Errorf("a value was created (%v)", err)
	}
}

// The service step on a machine that has no service: nothing to do, said by
// nothing, and not a failure. (With a service, the e2e uninstall cell runs it.)
func TestStoppingTheDatapathWithoutAService(t *testing.T) {
	if serviceInstalled() {
		t.Log("a plug service is installed on this machine: the step is left to the e2e cell")
		return
	}
	out := captureStderr(t)
	if !stopDatapathForUninstall() {
		t.Errorf("no service, and the step reports a leftover: %q", out())
	}
	if said := strings.TrimSpace(out()); said != "" {
		t.Errorf("no service, and the step said %q", said)
	}
}
