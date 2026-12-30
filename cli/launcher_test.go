package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A cached version binary must be used as-is - no download - and carry the
// .exe extension on Windows (Windows won't exec a versioned binary without
// it). The fake HOME keeps the real ~/.plug cache untouched.
func TestEnsureVersionCacheHit(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp) // what os.UserHomeDir reads on Windows

	name := "plug"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	// The store is not under $HOME on every platform any more (macOS runs the
	// core as root, so it lives somewhere the user cannot write). Point it at the
	// temp dir the same way fetchDigest is redirected, rather than assuming a
	// layout that is now per-OS.
	store := filepath.Join(tmp, "store")
	savedStore := versionsDir
	versionsDir = func() string { return store }
	defer func() { versionsDir = savedStore }()
	// The store guard now covers the cache HIT as well as the write, and on macOS
	// it demands a root-owned path that a test cannot create. Stand in for it
	// here, and assert that ensureVersion actually calls it in the test below.
	savedGuard := guardStorePath
	guardStorePath = func(string) {}
	defer func() { guardStorePath = savedGuard }()

	dir := filepath.Join(store, "9.9.9")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, name)
	// ensureVersion trusts a cached file only above 1 MiB (a truncated download
	// must not be reused) - write 2 MiB.
	if err := os.WriteFile(bin, make([]byte, 2<<20), 0o755); err != nil {
		t.Fatal(err)
	}

	// The cached core is verified against what the agent says it must hash to -
	// it is executed with privilege, so "it is already there" is not enough.
	sum, err := fileSHA256(bin)
	if err != nil {
		t.Fatal(err)
	}
	// Signed, because that is what a real agent answers now: the cached core is
	// executed with privilege and an unsigned one is refused outright, so a stub
	// without a signature would be testing a cluster that cannot exist.
	priv, restoreKey := testKey(t)
	defer restoreKey()
	saved := fetchDigest
	fetchDigest = func(_ config, osArch string) (coreAttestation, error) {
		return coreAttestation{sha256: sum, sig: signed(priv, osArch, sum)}, nil
	}
	defer func() { fetchDigest = saved }()

	got, err := ensureVersion("9.9.9", config{})
	if err != nil {
		t.Fatalf("a cache hit that MATCHES must not error: %v", err)
	}
	// It hands back the DESCRIPTOR it verified, not a path - that is what the
	// launcher then executes, so that nothing can be swapped in between. On
	// Linux that descriptor is on a copy of the checked bytes with no name
	// (privateCore), so what is compared is what it holds, not what it is called.
	if held, err := readerSHA256(got); err != nil || held != sum {
		t.Fatalf("ensureVersion handed back %q, which hashes to %q (%v), want the cached core's bytes (%q)", got.Name(), held, err, sum)
	}
	got.Close()

	// Same file, a digest that no longer matches: the cache must be discarded
	// rather than executed. The download that follows fails fast here (no
	// cluster), which is exactly how we know it did not reuse the file.
	fetchDigest = func(config, string) (coreAttestation, error) {
		return coreAttestation{sha256: strings.Repeat("a", 64)}, nil
	}
	if _, err := ensureVersion("9.9.9", config{}); err == nil {
		t.Fatal("a cached core whose hash does not match was accepted")
	}
	if _, serr := os.Stat(bin); serr == nil {
		t.Error("the mismatching cached core is still on disk - it must be removed, not left to be run")
	}
}

// A too-small cached file must NOT be trusted: ensureVersion falls through to
// the download path, which fails fast here (unreachable host) - proving the
// truncated cache was rejected.
// A truncated download left in the store must never be executed, and the guard
// that refuses it is a size floor: below a megabyte, a cached file is not a cache
// hit at all.
//
// This test used to assert none of that. It wrote its fixture under $HOME while
// macOS looks for the store in /var/db, and it pointed the config at a closed
// port, so fetchDigest failed and the branch carrying the size guard was never
// reached. What it actually proved was that a config naming a dead port returns
// an error. Replacing `fi.Size() > 1<<20` with `fi.Size() >= 0` left it green,
// and passing in 0.00 seconds because it never got as far as a download.
func TestEnsureVersionRejectsTruncatedCache(t *testing.T) {
	tmp := t.TempDir()
	name := "plug"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	store := filepath.Join(tmp, "store")
	savedStore := versionsDir
	versionsDir = func() string { return store }
	defer func() { versionsDir = savedStore }()
	savedGuard := guardStorePath
	guardStorePath = func(string) {}
	defer func() { guardStorePath = savedGuard }()

	dir := filepath.Join(store, "9.9.8")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, name)
	// Under the floor, and otherwise perfect: the right name, in the right place,
	// hashing to exactly what the agent announces. Size is the only thing wrong
	// with it, which is what makes this a test of the size guard and not of
	// something else that happens to reject it too.
	if err := os.WriteFile(bin, make([]byte, 1024), 0o755); err != nil {
		t.Fatal(err)
	}
	sum, err := fileSHA256(bin)
	if err != nil {
		t.Fatal(err)
	}
	priv, restoreKey := testKey(t)
	defer restoreKey()
	saved := fetchDigest
	fetchDigest = func(_ config, osArch string) (coreAttestation, error) {
		return coreAttestation{sha256: sum, sig: signed(priv, osArch, sum)}, nil
	}
	defer func() { fetchDigest = saved }()

	// The download that follows has nowhere to go, and that is how we know the
	// cached file was not handed back instead.
	got, err := ensureVersion("9.9.8", config{host: "127.0.0.1", port: "1"})
	if err == nil {
		got.Close()
		t.Fatal("a 1 KiB file in the store was accepted as the core, and macOS runs the core as root")
	}
	if strings.Contains(err.Error(), "hash") {
		t.Fatalf("the cache was rejected for its digest rather than its size, so this proves nothing "+
			"about the floor: %v", err)
	}
}

// The launcher is replaced on a NUMBER, which is all launcherFollow can see -
// but it is a thin thing (pick a version, verify a digest, exec the core) and
// goes untouched across most releases. Replacing it then costs a 9MB download
// and swaps a setuid ROOT binary for an identical one.
//
// The agent already publishes what each build must hash to, so compare before
// replacing. Here the digest matches this very test binary: updateLauncher must
// return before reaching the network - a config pointing nowhere would fatal()
// and take the test process with it if it did not.
func TestTheLauncherIsNotReplacedByAnIdenticalBuild(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skip("cannot locate the test binary")
	}
	sum, err := fileSHA256(self)
	if err != nil {
		t.Skip("cannot hash the test binary")
	}
	saved := fetchDigest
	fetchDigest = func(config, string) (coreAttestation, error) { return coreAttestation{sha256: sum}, nil }
	defer func() { fetchDigest = saved }()

	// A version that differs, so launcherFollow says "replace" and we reach the
	// digest comparison; a host that cannot be dialled, so any download fails
	// loudly rather than silently passing the test.
	updateLauncher(config{host: "127.0.0.1", port: "1"}, "9.9.9")
}

// The launcher is replaced ONLY when the agent announced a digest the bytes hash
// to AND the release signature over that hash checks out. Nothing else: not a
// missing digest, not a missing signature, not a signature from somebody else.
//
// The test this replaces asserted the opposite. "A digest the agent cannot give
// must NOT block the update" was the policy, and the code honoured it by
// skipping the hash and the signature and handing the result setuid root. It
// never called updateLauncher, so it would have stayed green through any change
// to that function, including the one that mattered. This one goes through
// updateLauncher with every brick injected, and watches whether replaceBinary
// is reached.
func TestTheLauncherIsReplacedOnlyWithADigestAndASignature(t *testing.T) {
	priv, restoreKey := testKey(t)
	defer restoreKey()

	// What the agent "serves": big enough to pass the size floor, and shaped
	// like an executable so only the attestation decides.
	served := make([]byte, 2<<20)
	copy(served, []byte{0x7f, 'E', 'L', 'F'})
	sum := fmt.Sprintf("%x", sha256.Sum256(served))
	osArch := runtime.GOOS + "-" + runtime.GOARCH

	savedDigest, savedDownload, savedReplace, savedAnswers := fetchDigest, getDownload, replaceBinary, launcherAnswersVersion
	defer func() {
		fetchDigest, getDownload, replaceBinary, launcherAnswersVersion = savedDigest, savedDownload, savedReplace, savedAnswers
	}()
	getDownload = func(config, string, string) ([]byte, error) { return served, nil }
	launcherAnswersVersion = func(string) string { return "" }

	_, attacker, _ := ed25519.GenerateKey(rand.Reader)
	for _, c := range []struct {
		name    string
		att     coreAttestation
		derr    error
		replace bool
		fails   bool // an error back from updateLauncher (tampering), as opposed to a quiet refusal (age)
	}{
		{"no digest at all", coreAttestation{}, errors.New("digest unavailable"), false, false},
		{"a digest and no signature", coreAttestation{sha256: sum}, nil, false, false},
		{"a digest and a stranger's signature", coreAttestation{sha256: sum, sig: signed(attacker, osArch, sum)}, nil, false, true},
		{"a digest that is not what arrived", coreAttestation{sha256: strings.Repeat("a", 64), sig: signed(priv, osArch, strings.Repeat("a", 64))}, nil, false, true},
		{"a digest and the release signature", coreAttestation{sha256: sum, sig: signed(priv, osArch, sum)}, nil, true, false},
	} {
		att, derr := c.att, c.derr
		fetchDigest = func(config, string) (coreAttestation, error) { return att, derr }
		replaced := false
		replaceBinary = func(_ string, data []byte, _ func(*os.File)) error {
			replaced = true
			if !bytes.Equal(data, served) {
				t.Errorf("%s: replaceBinary was handed bytes other than the ones admitted", c.name)
			}
			return nil
		}
		err := updateLauncher(config{host: "127.0.0.1", port: "1"}, "9.9.9")
		if replaced != c.replace {
			t.Errorf("%s: replaced = %v, want %v", c.name, replaced, c.replace)
		}
		if (err != nil) != c.fails {
			t.Errorf("%s: err = %v, want an error: %v", c.name, err, c.fails)
		}
	}
}

// The store guard has to cover the path that RUNS the cached binary, not only
// the path that writes it.
//
// It guarded the download alone, so a cache hit - the common case, and the one
// that ends in exec'ing that file with root privilege on macOS - reached the
// binary without the check the whole arrangement rests on. On macOS that check
// is what stands in for the TOCTOU defence Linux gets from /proc/self/fd: a
// parent somebody else can write is a parent somebody else can replace with a
// symlink, and no permission on the store itself would look wrong.
func TestTheStoreGuardCoversTheCacheHitAndNotOnlyTheWrite(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	store := filepath.Join(tmp, "store")
	savedStore := versionsDir
	versionsDir = func() string { return store }
	defer func() { versionsDir = savedStore }()

	var guarded []string
	savedGuard := guardStorePath
	guardStorePath = func(p string) { guarded = append(guarded, p) }
	defer func() { guardStorePath = savedGuard }()

	name := "plug"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dir := filepath.Join(store, "9.9.9")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("whatever"), 0o755); err != nil {
		t.Fatal(err)
	}

	// The digest will not match, so this returns an error - which is fine. What
	// is asserted is that the guard ran BEFORE any of that, on the store path.
	_, _ = ensureVersion("9.9.9", config{host: "127.0.0.1", port: "1"})

	if len(guarded) == 0 {
		t.Fatal("ensureVersion touched the store without checking it: a cache hit runs that binary with privilege")
	}
	if guarded[0] != dir {
		t.Errorf("guarded %q, want the version directory %q", guarded[0], dir)
	}
}
