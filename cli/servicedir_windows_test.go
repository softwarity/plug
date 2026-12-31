package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The directory a SYSTEM service runs its binary from must be writable by
// administrators and SYSTEM alone, whatever its owner had written there for
// themselves before the lock. Run against the real permissions, with the real
// icacls: an entry for Everyone, put on the directory and on the binary the
// way an account that owned them could, must be gone afterwards.
func TestTheServiceDirectoryKeepsNothingItsOwnerGrantedThemselves(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plug")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "plug.exe")
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	icacls := func(args ...string) string {
		out, _ := exec.Command("icacls.exe", args...).CombinedOutput()
		return string(out)
	}
	const everyone = "*S-1-1-0"
	icacls(dir, "/grant", everyone+":(OI)(CI)F")
	icacls(bin, "/grant", everyone+":F")
	if before := icacls(dir, "/findsid", everyone, "/T"); strings.Count(before, "SID Found") < 2 {
		t.Fatalf("the entries this test starts from were not written:\n%s", before)
	}

	owner, perms := lockServiceDir(dir)
	if owner != nil && os.Getenv("CI") == "" {
		t.Skipf("handing a directory to Administrators needs an elevated shell: %v", owner)
	}
	if owner != nil || perms != nil {
		t.Fatalf("lockServiceDir: owner %v, permissions %v", owner, perms)
	}
	if after := icacls(dir, "/findsid", everyone, "/T"); strings.Contains(after, "SID Found") {
		t.Errorf("an entry for Everyone outlived the lock:\n%s\n%s", after, icacls(dir, "/T"))
	}
	// Whoever may run plug still may: authenticated users read and execute.
	if after := icacls(dir, "/findsid", "*S-1-5-11", "/T"); strings.Count(after, "SID Found") < 2 {
		t.Errorf("authenticated users lost the directory or the binary:\n%s", icacls(dir, "/T"))
	}
	if got, err := os.ReadFile(bin); err != nil || string(got) != "binary" {
		t.Errorf("the binary reads %q, %v after the lock", got, err)
	}
	// Twice is once: the service does it again at each start.
	if owner, perms := lockServiceDir(dir); owner != nil || perms != nil {
		t.Errorf("a second lock: owner %v, permissions %v", owner, perms)
	}
}
