package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// A copy of a workload's files is left behind only by a session that died:
// the PID in its name says whose it is, and only a dead one's goes. A copy
// made before the PID was in the name goes once it is a week old. Anything
// else under the temp directory, a link of that name included, is never
// touched.
func TestStaleFileCopies(t *testing.T) {
	tmp := t.TempDir()
	mk := func(name string, age time.Duration) string {
		p := filepath.Join(tmp, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	dead := mk("plug-files-p111-123", 0)
	mk("plug-files-p222-456", 0)                           // alive
	mk("plug-files-p"+strconv.Itoa(os.Getpid())+"-789", 0) // this process
	oldLegacy := mk("plug-files-4242", 8*24*time.Hour)     // a week old, before the PID
	mk("plug-files-4343", time.Hour)                       // recent, before the PID
	mk("plug-files-pnope-1", 30*24*time.Hour)              // not a copy's name
	mk("plug-docker123", 30*24*time.Hour)                  // another prefix
	// A link of a copy's name (Windows may refuse to make one: then there is
	// simply none to ignore).
	_ = os.Symlink(tmp, filepath.Join(tmp, "plug-files-p333-1"))
	alive := func(pid int) bool { return pid == 222 }

	got := staleFileCopies(tmp, alive, time.Now())
	want := []string{oldLegacy, dead}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}
