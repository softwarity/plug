//go:build darwin

package tun

import (
	"os"
	"testing"
)

// TestAcquireClusterLeaderThenGraft checks the per-cluster lock: the first caller
// leads, a second caller for the SAME cluster grafts (does not lead), a different
// cluster leads on its own, and once the leader releases the slot frees again.
func TestAcquireClusterLeaderThenGraft(t *testing.T) {
	old := graftDir
	graftDir = t.TempDir()
	defer func() { graftDir = old }()

	leader1, rel1, err := AcquireCluster("host-a:2222")
	if err != nil || !leader1 {
		t.Fatalf("first acquire should lead: leader=%v err=%v", leader1, err)
	}

	leader2, rel2, _ := AcquireCluster("host-a:2222")
	if leader2 {
		t.Fatal("second acquire for the same cluster must graft, not lead")
	}
	rel2()

	leader3, rel3, _ := AcquireCluster("host-b:2222")
	if !leader3 {
		t.Fatal("a different cluster must lead on its own")
	}
	rel3()

	// Once the leader releases, the slot frees for a new leader.
	rel1()
	leader4, rel4, _ := AcquireCluster("host-a:2222")
	if !leader4 {
		t.Fatal("after the leader releases, a new leader must be possible")
	}
	rel4()
}

func TestDaemonAlive(t *testing.T) {
	old := graftDir
	graftDir = t.TempDir()
	defer func() { graftDir = old }()

	const key = "host-b:2222"
	if DaemonAlive(key) {
		t.Fatal("no daemon yet → DaemonAlive must be false")
	}
	leader, release, _ := AcquireCluster(key)
	if !leader {
		t.Fatal("first AcquireCluster should lead")
	}
	defer release()
	if !DaemonAlive(key) {
		t.Fatal("the lock is held → DaemonAlive must be true")
	}
	if pid := DaemonPID(key); pid != os.Getpid() {
		t.Fatalf("DaemonPID = %d, want this process %d", pid, os.Getpid())
	}
}

// /var/run/plug as an ordinary account finds it: a directory it may not write
// in, a lock it may read. That is every plug that is not setuid root, a build
// or a copy, and it must see the daemon all the same.
func TestDaemonAliveIsSeenByWhoeverMayOnlyReadTheLock(t *testing.T) {
	old := graftDir
	graftDir = t.TempDir()
	defer func() { graftDir = old }()

	const key = "host-c:2222"
	leader, release, _ := AcquireCluster(key)
	if !leader {
		t.Fatal("first AcquireCluster should lead")
	}
	defer release()
	if err := os.Chmod(lockPath(key), 0o444); err != nil {
		t.Fatal(err)
	}
	dir := graftDir
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) // the temporary directory is removed after this
	if !DaemonAlive(key) {
		t.Fatal("the lock is held and may be read: a daemon is alive, whoever asks")
	}
}

// Asking whether a daemon runs writes nothing: a lock no daemon ever took is a
// file that is not there, and stays so.
func TestDaemonAliveMakesNoLock(t *testing.T) {
	old := graftDir
	graftDir = t.TempDir()
	defer func() { graftDir = old }()

	const key = "host-d:2222"
	if DaemonAlive(key) {
		t.Fatal("no daemon ever took this lock")
	}
	left, err := os.ReadDir(graftDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("the probe left %d file(s) behind, the first %s", len(left), left[0].Name())
	}
}

// A lock that was held and is let go reads as no daemon, to whoever may only
// read it too.
func TestDaemonAliveSeesTheLockLetGo(t *testing.T) {
	old := graftDir
	graftDir = t.TempDir()
	defer func() { graftDir = old }()

	const key = "host-e:2222"
	leader, release, _ := AcquireCluster(key)
	if !leader {
		t.Fatal("first AcquireCluster should lead")
	}
	if err := os.Chmod(lockPath(key), 0o444); err != nil {
		t.Fatal(err)
	}
	if !DaemonAlive(key) {
		t.Fatal("the lock is held")
	}
	release()
	if DaemonAlive(key) {
		t.Fatal("the daemon let its lock go: none is alive")
	}
	// The probe did not keep it: the next daemon leads.
	again, releaseAgain, _ := AcquireCluster(key)
	if again {
		releaseAgain()
		return
	}
	t.Fatal("the probe kept the lock it had only asked about")
}
