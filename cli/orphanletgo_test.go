package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A dead session's share that the system has not let go of within the sweep's
// wait is left to finish beside the session. A mount asked for at that very
// path waits for it, a moment, instead of being handed the system's "Resource
// busy"; and when the system still holds it, the session says what is in the
// way and what to do, and asks the system for nothing.
func TestAMountWaitsForTheSystemToLetGoOfADeadSessionsShare(t *testing.T) {
	savedHeld, savedUnmount, savedWait, savedLast := mountHeld, unmountOrphan, orphanUnmountWait, orphanLastWait
	t.Cleanup(func() {
		mountHeld, unmountOrphan, orphanUnmountWait, orphanLastWait = savedHeld, savedUnmount, savedWait, savedLast
	})
	letGo := make(chan struct{})
	mountHeld = func(string) bool { return true }
	unmountOrphan = func(string) error { <-letGo; return nil }
	orphanUnmountWait, orphanLastWait = 50*time.Millisecond, 100*time.Millisecond

	at := filepath.Join(t.TempDir(), "data")
	if was, err := retireOrphanMount(at); !was || err == nil || !strings.Contains(err.Error(), "still giving up on it") {
		t.Fatalf("the sweep on a share the system holds: was=%v err=%v", was, err)
	}
	// Another path is nobody's business.
	if err := orphanLetGo(filepath.Join(t.TempDir(), "elsewhere")); err != nil {
		t.Errorf("a mount somewhere else was held back: %v", err)
	}
	err := orphanLetGo(at)
	if err == nil || !strings.Contains(err.Error(), at) || !strings.Contains(err.Error(), "Run the command again") {
		t.Fatalf("a mount where the dead share still is: %v, want the path and what to do", err)
	}
	close(letGo)
	deadline := time.Now().Add(5 * time.Second)
	for orphanLetGo(at) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the system let go, and the mount is still held back")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := orphanLetGo(at); err != nil {
		t.Errorf("once let go, the path is held back again: %v", err)
	}
}

// The same, from a session: nothing is asked of the OS's SMB client while a
// dead session's share is in the way, and the session is told why.
func TestASessionDoesNotMountOverAShareTheSystemStillHolds(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	smb := installFakeSMB(t)
	f := fakeMountSession(mountAgent)
	installFakeSession(t, f)
	mounts := geoMounts(t, "/data")
	savedLast := orphanLastWait
	orphanLastWait = 50 * time.Millisecond
	held := make(chan struct{})
	orphansPending.Store(filepath.Clean(mounts[0].path), held)
	t.Cleanup(func() { orphanLastWait = savedLast; orphansPending.Delete(filepath.Clean(mounts[0].path)) })

	_, err := startMountsAlone(config{host: "agent.example", port: "2222", mounts: mounts})
	if err == nil || !strings.Contains(err.Error(), "has not let go of it yet") || !strings.Contains(err.Error(), mounts[0].path) {
		t.Fatalf("startMounts said %v, want the share in the way named", err)
	}
	if mounted, _, _ := smb.seen(); len(mounted) != 0 {
		t.Errorf("the OS was asked to mount %d time(s) over a share it still holds", len(mounted))
	}

	// Let go while the helper started: the mount goes through.
	close(held)
	stop, err := startMountsAlone(config{host: "agent.example", port: "2222", mounts: mounts})
	if err != nil {
		t.Fatalf("once the system let go: %v", err)
	}
	stop()
	if mounted, _, _ := smb.seen(); len(mounted) != 1 {
		t.Errorf("mounted %d time(s) once the system let go, want once", len(mounted))
	}
}
