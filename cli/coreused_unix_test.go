//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// On Linux the store is in the user's own tree, and plug can be running as
// root under sudo. A mark planted there as a link must send neither a write
// nor a date to the file it names: it is replaced, never followed.
func TestAMarkPlantedAsALinkIsReplacedAndNeverFollowed(t *testing.T) {
	store := storeOfCores(t)
	dir := aCachedCore(t, store, "3.1.0", nil)

	theirs := filepath.Join(t.TempDir(), "somebody-elses-file")
	if err := os.WriteFile(theirs, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	longAgo := time.Now().Add(-90 * coreDay).Truncate(time.Second)
	if err := os.Chtimes(theirs, longAgo, longAgo); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(dir, coreMarkName)
	if err := os.Symlink(theirs, mark); err != nil {
		t.Fatal(err)
	}

	if used, ok := coreLastUsed(dir); ok {
		t.Fatalf("a link was read as a mark, dated %s: it says nothing about that core", used)
	}
	markCoreUsed(dir)

	fi, err := os.Lstat(mark)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the mark is %v (%v) after a launch, want a plain file in place of the link", fi, err)
	}
	if got, _ := os.ReadFile(theirs); string(got) != "theirs" {
		t.Errorf("the file the link named now reads %q", got)
	}
	if ti, err := os.Stat(theirs); err != nil || !ti.ModTime().Equal(longAgo) {
		t.Errorf("the file the link named is dated %v (%v), want it left at %v", ti.ModTime(), err, longAgo)
	}
}

// A link in the store, even under a version's name, is not a core: what it
// leads to is never emptied.
func TestALinkInTheStoreIsNotTrimmed(t *testing.T) {
	store := storeOfCores(t)
	elsewhere := aCachedCore(t, t.TempDir(), "0.9.0", []byte("theirs"))
	lastUsed(t, elsewhere, 40*coreDay)
	link := filepath.Join(store, "0.9.0")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}

	pruneUnusedCores("9.9.9")

	if !present(filepath.Join(elsewhere, coreBinaryName())) {
		t.Error("the purge emptied a directory outside the store, reached through a link")
	}
	if !present(link) {
		t.Error("the purge removed a link it has no business with")
	}
}
