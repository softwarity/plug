package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A filesystem that refuses a file its mode (some network and removable ones
// do) used to leave a binary nobody could run, found out later as "permission
// denied" at its exec. The refusal is now the error, at the write, and nothing
// is moved into place.
func TestABinaryThatCannotBeMadeExecutableIsNotInstalled(t *testing.T) {
	saved := makeExecutable
	makeExecutable = func(*os.File) error { return errors.New("operation not supported") }
	t.Cleanup(func() { makeExecutable = saved })

	dir := t.TempDir()
	target := filepath.Join(dir, "plug")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := replaceBinaryFile(target, []byte("new"), func(*os.File) { t.Error("granted a file that is not executable") })
	if err == nil || !strings.Contains(err.Error(), "executable") || !strings.Contains(err.Error(), "operation not supported") {
		t.Fatalf("replaceBinaryFile said %v, want the refusal named", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "old" {
		t.Errorf("the launcher in place reads %q after the failed update", got)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 1 {
		t.Errorf("%d files beside the launcher, want none left behind", len(left)-1)
	}
}
