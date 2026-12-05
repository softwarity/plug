package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The nsmb.conf section plug adds is scoped to its server and added once.
func TestNsmbSectionIsScopedAndIdempotent(t *testing.T) {
	sec := fmt.Sprintf(nsmbSection, "127.0.0.1")
	if !strings.Contains(sec, "[127.0.0.1]\nmc_on=no\n") {
		t.Fatalf("section = %q", sec)
	}
	if strings.Contains(sec, "[default]") {
		t.Fatal("never the [default] section: another server's mounts are not plug's to configure")
	}
	if !hasNsmbSection([]byte("[default]\nsoft=yes\n"+sec), "127.0.0.1") {
		t.Fatal("the section must be found once written")
	}
	if hasNsmbSection([]byte("[default]\nmc_on=no\n[127.0.0.2]\nmc_on=no\n"), "127.0.0.1") {
		t.Fatal("another server's section is not ours")
	}
	if hasNsmbSection(nil, "127.0.0.1") {
		t.Fatal("an absent file has no section")
	}
}

// Whether something is mounted is read off the kernel's table, never by a
// stat that a dead SMB server would hang: the root is a mount, a fresh
// directory is not, and /var spells itself /private/var there.
func TestMountedAtReadsTheTable(t *testing.T) {
	if !mountedAt("/") {
		t.Fatal("/ is a mount")
	}
	if mountedAt(t.TempDir()) {
		t.Fatal("a plain directory is no mount")
	}
	if got := realMountPath("/var/folders/x"); got != "/private/var/folders/x" {
		t.Fatalf("realMountPath = %q", got)
	}
}

// A dead session's mount that the system takes its time over does not hold
// up the session starting: past the bound it is said and left.
func TestRetireOrphanMountIsBounded(t *testing.T) {
	defer func(w time.Duration, u func(string) error) { orphanUnmountWait, unmountOrphan = w, u }(orphanUnmountWait, unmountOrphan)
	orphanUnmountWait = 100 * time.Millisecond
	block := make(chan struct{})
	defer close(block)
	unmountOrphan = func(string) error { <-block; return nil }
	start := time.Now()
	was, err := retireOrphanMount("/") // mounted, and the stub never returns
	if !was || err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("was=%v err=%v after %s", was, err, time.Since(start))
	}
}
