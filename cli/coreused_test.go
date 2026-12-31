package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const coreDay = 24 * time.Hour

// storeOfCores points the store at a temp directory. The guard of the real one
// is stood in for: on macOS it demands a root-owned path no test can make.
func storeOfCores(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp) // what os.UserHomeDir reads on Windows
	store := filepath.Join(tmp, "store")
	savedStore, savedGuard := versionsDir, guardStorePath
	versionsDir = func() string { return store }
	guardStorePath = func(string) {}
	t.Cleanup(func() { versionsDir, guardStorePath = savedStore, savedGuard })
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	return store
}

func coreBinaryName() string {
	if runtime.GOOS == "windows" {
		return "plug.exe"
	}
	return "plug"
}

// aCachedCore puts a core of that name in the store, with no mark: the state a
// plug older than the marks left every core in.
func aCachedCore(t *testing.T, store, name string, content []byte) string {
	t.Helper()
	dir := filepath.Join(store, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, coreBinaryName()), content, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// lastUsed dates the core in dir as used that long ago.
func lastUsed(t *testing.T, dir string, ago time.Duration) {
	t.Helper()
	mark := filepath.Join(dir, coreMarkName)
	if err := os.WriteFile(mark, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-ago)
	if err := os.Chtimes(mark, at, at); err != nil {
		t.Fatal(err)
	}
}

// markAge is how long ago the mark of the core in dir says it was used.
func markAge(t *testing.T, dir string) time.Duration {
	t.Helper()
	used, ok := coreLastUsed(dir)
	if !ok {
		t.Fatalf("the core in %s carries no mark", dir)
	}
	return time.Since(used)
}

func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// The rule itself: what a session launched within thirty days stays, what none
// did leaves, and nothing else in the store is touched.
func TestACoreNoSessionLaunchedForThirtyDaysLeavesTheStore(t *testing.T) {
	store := storeOfCores(t)
	kib := make([]byte, 1024)

	old := aCachedCore(t, store, "1.0.0", kib)
	lastUsed(t, old, 31*coreDay)
	oldBranch := aCachedCore(t, store, "dev+abc1234-hosted", kib)
	lastUsed(t, oldBranch, 40*coreDay)
	recent := aCachedCore(t, store, "1.1.0", kib)
	lastUsed(t, recent, 29*coreDay)
	// The core this launch is about to run, whatever its mark says.
	launched := aCachedCore(t, store, "2.0.0", kib)
	lastUsed(t, launched, 40*coreDay)
	// Cached by a plug that wrote no marks: nothing says when it last ran.
	unmarked := aCachedCore(t, store, "1.2.0", kib)
	// Not plug's: a name plug never gives a core, and a file.
	stranger := aCachedCore(t, store, "not a version", kib)
	lastUsed(t, stranger, 40*coreDay)
	note := filepath.Join(store, "notes.txt")
	if err := os.WriteFile(note, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}

	said := captureStderr(t)
	pruneUnusedCores("2.0.0")
	out := said()

	for _, gone := range []string{old, oldBranch} {
		if present(gone) {
			t.Errorf("%s was not launched for more than thirty days and is still in the store", filepath.Base(gone))
		}
	}
	for _, kept := range []string{recent, launched, unmarked, stranger, note} {
		if !present(kept) {
			t.Errorf("%s was removed, and must stay", filepath.Base(kept))
		}
	}
	if !present(filepath.Join(launched, coreBinaryName())) {
		t.Error("the core this launch runs lost its binary")
	}
	if age := markAge(t, unmarked); age > time.Minute {
		t.Errorf("the core without a mark was dated %s ago, want now: its thirty days start today", age)
	}
	if !strings.Contains(out, "removed 2 cached core(s)") || !strings.Contains(out, "30 days") || !strings.Contains(out, "2 KB") {
		t.Errorf("the purge said %q, want the two cores, the thirty days and what they weighed", out)
	}

	// Nothing left to remove: nothing is said.
	said = captureStderr(t)
	pruneUnusedCores("2.0.0")
	if out := said(); out != "" {
		t.Errorf("a purge that removed nothing said %q", out)
	}
}

// Thirty days to the second: at thirty days a core stays, past them it goes.
func TestTheThirtyDaysAreCountedExactly(t *testing.T) {
	now := time.Now()
	if coreIsStale(now.Add(-30*coreDay), now) {
		t.Error("a core used exactly thirty days ago is called unused")
	}
	if !coreIsStale(now.Add(-30*coreDay-time.Second), now) {
		t.Error("a core used thirty days and a second ago is still called in use")
	}
	if coreIsStale(now.Add(time.Hour), now) {
		t.Error("a mark dated in the future (a clock set back) makes its core unused")
	}
}

// One write a day: a launch whose core already carries a mark of the day only
// reads it.
func TestALaunchDatesItsCoreOnceADay(t *testing.T) {
	store := storeOfCores(t)
	dir := aCachedCore(t, store, "3.0.0", nil)

	markCoreUsed(dir)
	if age := markAge(t, dir); age > time.Minute {
		t.Fatalf("a first launch dated its core %s ago", age)
	}

	lastUsed(t, dir, 2*time.Hour)
	markCoreUsed(dir)
	if age := markAge(t, dir); age < time.Hour {
		t.Errorf("a mark two hours old was written again (it now reads %s): one write a launch, not one a day", age)
	}

	lastUsed(t, dir, 25*time.Hour)
	markCoreUsed(dir)
	if age := markAge(t, dir); age > time.Minute {
		t.Errorf("a mark of the day before still reads %s after a launch", age)
	}
}

// A session that outlasts the thirty days keeps its own core: the launcher
// dates it again for as long as it waits for that core, and stops with it.
func TestASessionThatLastsKeepsItsCoreDated(t *testing.T) {
	store := storeOfCores(t)
	dir := aCachedCore(t, store, "3.0.0", nil)
	lastUsed(t, dir, 40*coreDay)

	saved := coreMarkEvery
	coreMarkEvery = 20 * time.Millisecond
	t.Cleanup(func() { coreMarkEvery = saved })

	stop := keepCoreMarked(dir)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if used, ok := coreLastUsed(dir); ok && time.Since(used) < time.Minute {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("the core of a running session was never dated again")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()

	// The session is over: nothing dates that core any more.
	lastUsed(t, dir, 40*coreDay)
	time.Sleep(10 * coreMarkEvery)
	if age := markAge(t, dir); age < 39*coreDay {
		t.Errorf("the core was dated again (%s ago) after its session had ended", age)
	}
}

// signedCore makes the agent of the test announce, and sign, those bytes.
func signedCore(t *testing.T, data []byte) {
	t.Helper()
	priv, restoreKey := testKey(t)
	sum := fmt.Sprintf("%x", sha256.Sum256(data))
	savedDigest := fetchDigest
	fetchDigest = func(_ config, osArch string) (coreAttestation, error) {
		return coreAttestation{sha256: sum, sig: signed(priv, osArch, sum)}, nil
	}
	t.Cleanup(func() { fetchDigest = savedDigest; restoreKey() })
}

// The usual launch: the core is in the cache. It is dated, and that is all:
// the store did not grow, so nothing is trimmed and nothing is looked at.
func TestALaunchFromTheCacheDatesItsCoreAndTrimsNothing(t *testing.T) {
	store := storeOfCores(t)
	core := make([]byte, 2<<20) // above the floor under which a cached file is not trusted
	dir := aCachedCore(t, store, "9.9.9", core)
	signedCore(t, core)
	neighbour := aCachedCore(t, store, "1.0.0", nil)
	lastUsed(t, neighbour, 40*coreDay)

	f, err := ensureVersion("9.9.9", config{})
	if err != nil {
		t.Fatalf("the cached core was refused: %v", err)
	}
	f.Close()

	if age := markAge(t, dir); age > time.Minute {
		t.Errorf("the launched core is dated %s ago", age)
	}
	if !present(neighbour) {
		t.Error("a launch served from the cache trimmed the store: that is for the launch that makes it grow")
	}
}

// The launch that downloads a core is the one that trims the store: the new
// core is dated, and what no session launched for thirty days leaves.
func TestALaunchThatDownloadsACoreTrimsTheStore(t *testing.T) {
	store := storeOfCores(t)
	served := make([]byte, 2<<20)
	copy(served, []byte{0x7f, 'E', 'L', 'F'})
	signedCore(t, served)
	savedDownload := getDownload
	getDownload = func(config, string, string) ([]byte, error) { return served, nil }
	t.Cleanup(func() { getDownload = savedDownload })

	unused := aCachedCore(t, store, "1.0.0", nil)
	lastUsed(t, unused, 40*coreDay)
	inUse := aCachedCore(t, store, "1.1.0", nil)
	lastUsed(t, inUse, 5*coreDay)

	said := captureStderr(t)
	f, err := ensureVersion("9.9.9", config{})
	out := said()
	if err != nil {
		t.Fatalf("the downloaded core was refused: %v", err)
	}
	f.Close()

	dir := filepath.Join(store, "9.9.9")
	if !present(filepath.Join(dir, coreBinaryName())) {
		t.Fatal("the downloaded core is not in the store")
	}
	if age := markAge(t, dir); age > time.Minute {
		t.Errorf("the downloaded core is dated %s ago", age)
	}
	if present(unused) {
		t.Error("a core no session launched for forty days is still there after a download")
	}
	if !present(inUse) {
		t.Error("a core launched five days ago was removed")
	}
	if !strings.Contains(out, "removed 1 cached core(s)") {
		t.Errorf("the launch said %q, want the core it removed", out)
	}
}
