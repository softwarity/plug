package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// execTarget names the verified core in a way nothing can substitute.
//
// plug checks the cached core against the digest the agent serves, then runs it
// with the privilege plug holds - ambient capabilities here, root on macOS.
// Checking a PATH and then executing that PATH leaves a gap between the two,
// and whatever can write into the cache during that gap runs with that
// privilege. What can write there is anything running as the user: the
// postinstall of the very project plug is launching, for one.
//
// A descriptor is bound to an inode. /proc/self/fd/N resolves to the file the
// descriptor holds, so a binary swapped in at that path afterwards is a
// different file and never the one that runs. The descriptor is handed to the
// child as its fd 3 (ExtraFiles), which is why the number is fixed here.
//
// This is what fexecve does on Linux when execveat is not available, and it
// costs nothing: no extra privilege, no change of layout, no second read.
func execTarget(f *os.File) (string, []*os.File) {
	return "/proc/self/fd/3", []*os.File{f}
}

// The first core that can run from a file with no name. Before it, a core
// named itself by its path to start its child (os.Executable), and a file with
// no name has no path to give: run from one, it started no session at all.
const privateCoreMajor, privateCoreMinor = 3, 2

// openUnnamed creates a file with no name in dir: in no directory, reachable
// through its descriptor alone, and gone with the last one that holds it,
// however the process ends. A var, so a test can stand in for a filesystem
// that has none (NFS).
var openUnnamed = func(dir string) (*os.File, error) {
	fd, err := unix.Open(dir, unix.O_TMPFILE|unix.O_RDWR|unix.O_CLOEXEC, 0o500)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(dir, "plug (the copy that runs)")), nil
}

// privateCore hands back, for the verified core f, a copy nothing else on the
// machine can write, and that copy is what runs.
//
// A descriptor names an inode, which closes the swap of one file for another
// at the path. It does not close a write INTO that inode: the cached core is
// the user's, anything running as the user may open it and rewrite it in
// place between the moment plug has measured it and the moment it runs, and
// what runs then holds the privilege plug hands it. Linux has no lock an owner
// can put on their own file against their own account.
//
// So the bytes are copied into a file with no name, measured as they are
// written, and that file is what is executed. Nobody can open it by a path it
// does not have, and the kernel refuses a process that holds less privilege
// than this one the way in through /proc. The descriptor handed back is
// read-only: the kernel will not run a file something still holds open for
// writing.
//
// Where it cannot be done the core runs from the store, as it did: a core from
// before privateCore's version, a filesystem with no unnamed files, a disk
// that is full. A copy whose bytes are not the ones measured is refused.
func privateCore(f *os.File, want, version string) (*os.File, error) {
	if versionBefore(version, privateCoreMajor, privateCoreMinor) {
		return f, nil
	}
	fromStore := func() (*os.File, error) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	p, err := openUnnamed(filepath.Dir(f.Name()))
	if err != nil {
		return fromStore()
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(p, h), f); err != nil {
		p.Close()
		return fromStore()
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != want {
		p.Close()
		f.Close()
		return nil, fmt.Errorf("%s changed while plug was reading it, after it had been checked: something on this machine is rewriting the cached core", f.Name())
	}
	ro, err := os.Open("/proc/self/fd/" + strconv.Itoa(int(p.Fd())))
	p.Close()
	if err != nil {
		return fromStore()
	}
	f.Close()
	return ro, nil
}
