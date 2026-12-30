package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The gap this closes, reproduced: verify a file, have it replaced at its path,
// and run what was verified anyway.
//
// plug runs the cached core with the privilege it holds - ambient capabilities
// on Linux, root on macOS. If the check reads a PATH and the exec re-reads that
// same path, whatever wins the race between them runs privileged, and what can
// write into the cache is anything running as the user: the postinstall of the
// project plug is launching, for one.
//
// This test does not exercise plug's own launcher (that needs a cluster and a
// privileged install). It exercises the PRIMITIVE the launcher relies on, which
// is where the property actually lives: a descriptor is bound to an inode, so
// replacing the file at its path afterwards reaches a different file.
func TestExecTargetRunsTheVerifiedBytesNotThePath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "core")

	if err := os.WriteFile(path, []byte("#!/bin/sh\necho VERIFIED\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// What the launcher does: open, and from here on speak only of this
	// descriptor.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// The swap, after the check and before the run - atomically, the way an
	// attacker would rather than by truncating in place.
	other := filepath.Join(dir, "swapped")
	if err := os.WriteFile(other, []byte("#!/bin/sh\necho SUBSTITUTED\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}

	target, extra := execTarget(f)
	cmd := exec.Command(target)
	cmd.ExtraFiles = extra
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("running the verified descriptor failed: %v (%s)", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "VERIFIED" {
		t.Fatalf("ran %q - the substituted file won the race, which is the whole defect", got)
	}

	// And the counter-proof, so the test cannot pass for the wrong reason: by
	// PATH, the substitution DOES take. If this ever prints VERIFIED, the swap
	// above stopped working and the assertion before it proves nothing.
	byPath, err := exec.Command(path).CombinedOutput()
	if err != nil {
		t.Fatalf("running by path failed: %v (%s)", err, byPath)
	}
	if got := strings.TrimSpace(string(byPath)); got != "SUBSTITUTED" {
		t.Fatalf("by path ran %q, want SUBSTITUTED - the swap did not happen, so this test proves nothing", got)
	}
}

// runByDescriptor runs what the launcher would: the core, named by its descriptor.
func runByDescriptor(t *testing.T, core *os.File) string {
	t.Helper()
	target, extra := execTarget(core)
	cmd := exec.Command(target)
	cmd.ExtraFiles = extra
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("running the core by its descriptor: %v (%s)", err, out)
	}
	return strings.TrimSpace(string(out))
}

func cachedCore(t *testing.T, body string) (path, want string, f *os.File) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "plug")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	want = fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	f, err := openVerified(path, want)
	if err != nil {
		t.Fatal(err)
	}
	return path, want, f
}

// The gap a descriptor leaves open, and what closes it. The cached core is the
// user's file: anything running as the user can write INTO it, same inode,
// between the check and the run, and a descriptor on that inode then runs the
// rewrite with the privilege plug hands it. The core that runs is therefore a
// copy with no name, measured as it is written: in no directory, read-only,
// and untouched by what happens to the cached file afterwards.
func TestTheCoreRunsFromACopyNothingElseCanRewrite(t *testing.T) {
	path, want, f := cachedCore(t, "#!/bin/sh\necho VERIFIED\n")
	core, err := privateCore(f, want, "3.2.0")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	if core == f {
		if os.Getenv("CI") != "" {
			t.Fatal("no unnamed file could be made in the test's directory: on a runner's filesystem there must be")
		}
		t.Skip("this filesystem has no unnamed files: the core runs from the store here")
	}
	if ents, _ := os.ReadDir(filepath.Dir(path)); len(ents) != 1 {
		t.Errorf("%d entries beside the cached core, want none: the copy must have no name", len(ents)-1)
	}
	if _, err := core.Write([]byte("#")); err == nil {
		t.Error("the copy can be written through the descriptor that is handed to the exec")
	}

	// The rewrite, in place: the same inode the check read.
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho REWRITTEN\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := runByDescriptor(t, core); got != "VERIFIED" {
		t.Fatalf("ran %q: what was written into the cached core after the check is what ran", got)
	}
	// The counter-proof: a descriptor on the cached file itself runs the rewrite.
	g, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if got := runByDescriptor(t, g); got != "REWRITTEN" {
		t.Fatalf("the cached file ran %q after being rewritten in place: this test no longer shows the gap it closes", got)
	}
}

// A core published before it could run with no name runs from the store, as
// every launcher ran it: it starts its child by its own path.
func TestACoreFromBeforeTheCopyRunsFromTheStore(t *testing.T) {
	for _, v := range []string{"3.1.1", "2.34.0"} {
		_, want, f := cachedCore(t, "#!/bin/sh\necho OLD\n")
		core, err := privateCore(f, want, v)
		if err != nil || core != f {
			t.Errorf("a core %s: %v, handed a copy=%v, want the cached file itself", v, err, core != f)
		}
		f.Close()
	}
	// A branch build has no number to compare: it is this code, and takes the copy.
	_, want, f := cachedCore(t, "#!/bin/sh\necho DEV\n")
	core, err := privateCore(f, want, "dev+9f2a1c")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	if core == f && os.Getenv("CI") != "" {
		t.Error("a branch build's core ran from the store")
	}
}

// Rewritten between the check and the copy: the copy is not what was checked,
// and nothing runs.
func TestACoreRewrittenBeforeItIsCopiedIsRefused(t *testing.T) {
	path, want, f := cachedCore(t, "#!/bin/sh\necho VERIFIED\n")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho REWRITTEN\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	core, err := privateCore(f, want, "3.2.0")
	if err == nil {
		core.Close()
		t.Fatal("a core rewritten after its check was handed to the exec")
	}
	if !strings.Contains(err.Error(), "changed while plug was reading it") {
		t.Errorf("refused with %q, want the reason", err)
	}
}

// A filesystem with no unnamed files (a home on NFS): the core runs from the
// store, as it did, and the session starts.
func TestWhereNoUnnamedFileCanBeMadeTheCoreRunsFromTheStore(t *testing.T) {
	saved := openUnnamed
	t.Cleanup(func() { openUnnamed = saved })
	openUnnamed = func(string) (*os.File, error) { return nil, syscall.EOPNOTSUPP }
	_, want, f := cachedCore(t, "#!/bin/sh\necho VERIFIED\n")
	core, err := privateCore(f, want, "3.2.0")
	if err != nil || core != f {
		t.Fatalf("%v, handed a copy=%v, want the cached file itself", err, core != f)
	}
	defer core.Close()
	if got := runByDescriptor(t, core); got != "VERIFIED" {
		t.Errorf("ran %q", got)
	}
}
