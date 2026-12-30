package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// What `plug uninstall` does is deletion, at euid 0 on macOS, of paths that
// include /usr/local/bin/plug: no test may run the verb. They run runUninstall
// over a tree of their own, with the per-OS steps replaced by ones that record.

type uninstallRun struct {
	home, plugDir, store, binA, binB, cached string
	t                                        uninstallTargets
	s                                        uninstallSteps
	order                                    []string
}

func newUninstallRun(t *testing.T) *uninstallRun {
	t.Helper()
	root := t.TempDir()
	r := &uninstallRun{home: filepath.Join(root, "home")}
	r.plugDir = filepath.Join(r.home, ".plug")
	r.store = filepath.Join(root, "db", "plug", "versions")
	r.binA = filepath.Join(r.home, ".local", "bin", "plug")
	r.binB = filepath.Join(root, "usr", "local", "bin", "plug")
	r.cached = filepath.Join(r.plugDir, "versions", "3.1.0", "plug")
	for _, f := range []string{
		filepath.Join(r.plugDir, "work.conf"),
		filepath.Join(r.plugDir, "known_hosts"),
		r.cached,
		filepath.Join(r.store, "3.1.0", "plug"),
		r.binA,
		r.binB,
	} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r.t = uninstallTargets{
		plugDir:  r.plugDir,
		stores:   []string{r.store},
		binaries: []string{r.binA, r.binB, r.binA, r.cached},
	}
	r.s = uninstallSteps{
		datapath: func() bool {
			// Before the files it runs from: nothing may be gone yet.
			for _, f := range []string{r.binA, r.binB, r.cached, r.store} {
				if _, err := os.Stat(f); err != nil {
					t.Errorf("the datapath's holder was stopped after %s was removed", f)
				}
			}
			r.order = append(r.order, "datapath")
			return true
		},
		unloadLegacy: func() { r.order = append(r.order, "unload") },
		removeBinary: func(p string) error { r.order = append(r.order, "rm "+p); return os.Remove(p) },
		traces:       func() bool { r.order = append(r.order, "traces"); return true },
		root:         func() bool { return false },
	}
	return r
}

func gone(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s is still there", p)
		}
	}
}

func kept(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s is gone: %v", p, err)
		}
	}
}

func lines(out string) []string {
	var l []string
	for _, s := range strings.Split(strings.TrimSpace(out), "\n") {
		l = append(l, strings.TrimPrefix(strings.TrimRight(s, "\r"), "[plug] "))
	}
	return l
}

// The run a user sees on a healthy machine, word for word and in order: the
// store, each binary once, the profiles kept, and the one line that says it
// is done.
func TestUninstallRemovesPlugAndKeepsTheProfiles(t *testing.T) {
	r := newUninstallRun(t)
	out := captureStderr(t)
	complete := runUninstall(r.t, r.s, false)
	said := lines(out())
	want := []string{
		"removed the core store at " + r.store,
		"removed " + r.binA,
		"removed " + r.binB,
		"removed " + r.cached,
		"kept your profiles in " + r.plugDir + " (cache cleared)",
		"plug uninstalled.",
	}
	if strings.Join(said, "\n") != strings.Join(want, "\n") {
		t.Errorf("said:\n  %s\nwant:\n  %s", strings.Join(said, "\n  "), strings.Join(want, "\n  "))
	}
	if !complete {
		t.Error("a run that removed everything says it is incomplete")
	}
	gone(t, r.store, r.binA, r.binB, r.cached, filepath.Join(r.plugDir, "versions"))
	kept(t, filepath.Join(r.plugDir, "work.conf"), filepath.Join(r.plugDir, "known_hosts"))
	// The store's parent goes with it when nothing else is in it.
	gone(t, filepath.Dir(r.store))
	if got := strings.Join(r.order, ","); got != "datapath,rm "+r.binA+",rm "+r.binB+",rm "+r.cached+",traces" {
		t.Errorf("steps ran as %s", got)
	}
}

func TestUninstallPurgeTakesTheProfilesToo(t *testing.T) {
	r := newUninstallRun(t)
	out := captureStderr(t)
	complete := runUninstall(r.t, r.s, true)
	said := lines(out())
	if !complete || len(said) < 2 || said[len(said)-2] != "removed all config in "+r.plugDir || said[len(said)-1] != "plug uninstalled." {
		t.Errorf("complete=%v, said %q", complete, said)
	}
	gone(t, r.plugDir, r.binA, r.binB, r.store)
}

// A binary that stays is named, and the last line no longer says the machine
// is clean: it used to stay silent and say "plug uninstalled." all the same.
func TestUninstallNamesABinaryItCouldNotRemove(t *testing.T) {
	r := newUninstallRun(t)
	r.s.removeBinary = func(p string) error {
		if p == r.binB {
			return errors.New("permission denied")
		}
		return os.Remove(p)
	}
	out := captureStderr(t)
	complete := runUninstall(r.t, r.s, false)
	said := lines(out())
	if complete {
		t.Error("a run that left a binary says it is complete")
	}
	if !contains(said, "could not remove "+r.binB+" (permission denied): remove it by hand") {
		t.Errorf("the binary left behind is not named: %q", said)
	}
	if said[len(said)-1] != "plug uninstalled, except what is named above." {
		t.Errorf("last line: %q", said[len(said)-1])
	}
	kept(t, r.binB)
	gone(t, r.binA, r.cached) // the rest is done all the same
}

// A core store that cannot be removed was named and then forgotten: the last
// line said "plug uninstalled." over it.
func TestUninstallIsIncompleteWhenTheCoreStoreStays(t *testing.T) {
	r := newUninstallRun(t)
	bad := unremovableStore(t, r.store)
	r.t.stores = []string{bad}
	out := captureStderr(t)
	complete := runUninstall(r.t, r.s, false)
	said := lines(out())
	if complete {
		t.Error("a run that left a core store says it is complete")
	}
	named := false
	for _, l := range said {
		if strings.HasPrefix(l, "could not remove the core store at "+bad) && strings.HasSuffix(l, "- remove it by hand") {
			named = true
		}
	}
	if !named {
		t.Errorf("the store left behind is not named: %q", said)
	}
	if said[len(said)-1] != "plug uninstalled, except what is named above." {
		t.Errorf("last line: %q", said[len(said)-1])
	}
}

// What holds the datapath could not be stopped: said by the step, counted by
// the run, and the files are removed all the same.
func TestUninstallIsIncompleteWhenTheDatapathHolderStays(t *testing.T) {
	r := newUninstallRun(t)
	r.s.datapath = func() bool { return false }
	out := captureStderr(t)
	complete := runUninstall(r.t, r.s, false)
	said := lines(out())
	if complete || said[len(said)-1] != "plug uninstalled, except what is named above." {
		t.Errorf("complete=%v, last line %q", complete, said[len(said)-1])
	}
	gone(t, r.binA, r.binB, r.store)
}

func TestUninstallIsIncompleteWhenTheInstallersTracesStay(t *testing.T) {
	r := newUninstallRun(t)
	r.s.traces = func() bool { return false }
	out := captureStderr(t)
	complete := runUninstall(r.t, r.s, false)
	said := lines(out())
	if complete || said[len(said)-1] != "plug uninstalled, except what is named above." {
		t.Errorf("complete=%v, last line %q", complete, said[len(said)-1])
	}
}

// The retired root daemon: untouched and named without root, unloaded and
// removed with it, and not a word when the machine never had it.
func TestUninstallAndTheRetiredDaemon(t *testing.T) {
	legacy := func(r *uninstallRun) []string {
		dir := filepath.Join(filepath.Dir(r.home), "legacy")
		files := []string{filepath.Join(dir, "plugd.plist"), filepath.Join(dir, "plug.sock"), filepath.Join(dir, "never-there")}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range files[:2] {
			if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return files
	}
	t.Run("without root it is named and left", func(t *testing.T) {
		r := newUninstallRun(t)
		r.t.legacy = legacy(r)
		out := captureStderr(t)
		complete := runUninstall(r.t, r.s, false)
		said := lines(out())
		if !contains(said, "found leftovers from the old root daemon - remove them with:  sudo plug uninstall") {
			t.Errorf("said %q", said)
		}
		if complete || said[len(said)-1] != "plug uninstalled, except what is named above." {
			t.Errorf("complete=%v, last line %q", complete, said[len(said)-1])
		}
		kept(t, r.t.legacy[0], r.t.legacy[1])
		if contains(r.order, "unload") {
			t.Error("the retired daemon was unloaded without root")
		}
	})
	t.Run("with root it is unloaded and removed", func(t *testing.T) {
		r := newUninstallRun(t)
		r.t.legacy = legacy(r)
		r.s.root = func() bool { return true }
		out := captureStderr(t)
		complete := runUninstall(r.t, r.s, false)
		said := lines(out())
		if !complete || !contains(said, "removed the old root daemon and its files") {
			t.Errorf("complete=%v, said %q", complete, said)
		}
		gone(t, r.t.legacy[0], r.t.legacy[1])
		if len(r.order) < 2 || r.order[0] != "datapath" || r.order[1] != "unload" {
			t.Errorf("steps ran as %v", r.order)
		}
	})
	t.Run("a machine that never had it hears nothing of it", func(t *testing.T) {
		r := newUninstallRun(t)
		r.t.legacy = []string{filepath.Join(r.home, "never-there")}
		r.s.root = func() bool { return true }
		out := captureStderr(t)
		runUninstall(r.t, r.s, false)
		for _, l := range lines(out()) {
			if strings.Contains(l, "root daemon") {
				t.Errorf("said %q", l)
			}
		}
		if contains(r.order, "unload") {
			t.Error("unloaded a daemon that was never there")
		}
	})
}

// The real list, read off a home of the test's own: where the installer puts
// the binary, the binary running this, and each cached core under ~/.plug.
// The store that lives with the config is not listed apart from it.
func TestMachineTargetsAreWhereAnInstallPutsThings(t *testing.T) {
	home := t.TempDir()
	plugDir := filepath.Join(home, ".plug")
	for _, v := range []string{"3.0.0", "3.1.0"} {
		if err := os.MkdirAll(filepath.Join(plugDir, "versions", v), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	saved := versionsDir
	system := filepath.Join(home, "db", "versions")
	versionsDir = func() string { return system }
	t.Cleanup(func() { versionsDir = saved })

	got := machineTargets(home, plugDir)
	if got.plugDir != plugDir {
		t.Errorf("plugDir = %s", got.plugDir)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if r, err := filepath.EvalSymlinks(self); err == nil {
		self = r
	}
	for _, want := range []string{
		filepath.Join(home, ".local", "bin", "plug"),
		self,
		filepath.Join(plugDir, "versions", "3.0.0", "plug"),
		filepath.Join(plugDir, "versions", "3.1.0", "plug"),
	} {
		if !contains(got.binaries, want) {
			t.Errorf("the binaries do not name %s: %q", want, got.binaries)
		}
	}
	if !contains(got.stores, system) {
		t.Errorf("the stores do not name the system store %s: %q", system, got.stores)
	}
	if contains(got.stores, filepath.Join(plugDir, "versions")) {
		t.Errorf("the cache under the config is listed as a store of its own: %q", got.stores)
	}
	if !contains(got.legacy, launchdPlist) || !contains(got.legacy, systemdUnit) || len(got.legacy) != 2+len(leftoverFiles) {
		t.Errorf("legacy = %q", got.legacy)
	}

	// With the store under the config (Linux, Windows), nothing is listed twice.
	versionsDir = func() string { return filepath.Join(plugDir, "versions") }
	if again := machineTargets(home, plugDir); runtime.GOOS != "darwin" && len(again.stores) != 0 {
		t.Errorf("stores = %q, want none: the cache goes with the config", again.stores)
	}
}

// The steps the verb really runs are all there: a nil one would be a panic in
// the middle of a removal.
func TestMachineStepsAreAllThere(t *testing.T) {
	s := machineSteps()
	if s.datapath == nil || s.unloadLegacy == nil || s.removeBinary == nil || s.traces == nil || s.root == nil {
		t.Errorf("a step is missing: %+v", s)
	}
	if runtime.GOOS != "windows" && uninstallNeeds() != "" {
		t.Errorf("uninstall refuses to start here: %q", uninstallNeeds())
	}
}

func TestPathWithout(t *testing.T) {
	const dir = `C:\Users\me\AppData\Local\Programs\plug`
	for _, c := range []struct {
		name, list, want string
		removed          bool
	}{
		{"in the middle", `C:\a;` + dir + `;C:\b`, `C:\a;C:\b`, true},
		{"last, as the installer appends it", `C:\a;%USERPROFILE%\bin;` + dir, `C:\a;%USERPROFILE%\bin`, true},
		{"the only entry", dir, "", true},
		{"another case", `C:\a;c:\users\ME\appdata\local\programs\PLUG`, `C:\a`, true},
		{"a trailing separator", `C:\a;` + dir + `\`, `C:\a`, true},
		{"twice", dir + `;C:\a;` + dir, `C:\a`, true},
		{"not there", `C:\a;C:\b`, `C:\a;C:\b`, false},
		{"a longer path that starts the same", `C:\a;` + dir + `-old`, `C:\a;` + dir + `-old`, false},
		{"nothing else is edited", `C:\a;;C:\b\;` + dir + `;`, `C:\a;;C:\b\;`, true},
		{"an empty value", "", "", false},
	} {
		got, removed := pathWithout(c.list, dir)
		if got != c.want || removed != c.removed {
			t.Errorf("%s: pathWithout(%q) = %q, %v; want %q, %v", c.name, c.list, got, removed, c.want, c.removed)
		}
	}
	if got, removed := pathWithout(`C:\a;;C:\b`, ""); got != `C:\a;;C:\b` || removed {
		t.Errorf("an empty directory removed something: %q, %v", got, removed)
	}
}
