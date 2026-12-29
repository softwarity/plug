//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The directory a mount covers is judged on its descriptor, and the mount goes
// through that descriptor: a path judged and then resolved again is two
// questions, and the directory can change between them. A stranger's uid makes
// the test's own directory foreign, which is the comparison plug makes with
// CAP_SYS_ADMIN in hand.
func TestTheMountpointIsJudgedOnItsDescriptor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := openMountpoint(dir, os.Getuid())
	if err != nil {
		t.Fatalf("the person's own directory was refused: %v", err)
	}
	f.Close()

	if _, err := openMountpoint(dir, stranger()); err == nil || !strings.Contains(err.Error(), "refusing to mount at "+dir) {
		t.Fatalf("a directory that is not the person's was opened to be mounted over: %v", err)
	}

	// A link at the path is followed, and judged where it lands.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	f, err = openMountpoint(link, os.Getuid())
	if err != nil {
		t.Fatalf("a link to the person's own directory was refused: %v", err)
	}
	landed, _ := f.Stat()
	want, _ := os.Stat(dir)
	f.Close()
	if !os.SameFile(landed, want) {
		t.Fatal("the descriptor is not the directory the link lands on")
	}

	// A file is not a mountpoint.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := openMountpoint(file, os.Getuid()); err == nil {
		f.Close()
		t.Fatal("a file was opened as a mountpoint")
	}
}
