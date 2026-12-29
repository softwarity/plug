package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Linux mounts the share with the kernel's cifs module directly - mount(2)
// with the options the module parses itself - so cifs-utils' mount.cifs helper
// is not needed: plug holds cap_sys_admin (granted at install for the TUN)
// and that is what mount(2) asks. The mount is given the user's uid/gid so
// the command, which runs as the user, reads and writes it as its own.
//
// The child runs under a mount-namespace shim (tun.Run); the mount is made
// here, before the child exists, in the namespace it will clone from.

func mountSMBShare(t mountTarget, path string) (string, error) {
	if err := ensureMountpoint(path); err != nil {
		return "", err
	}
	host, port, err := net.SplitHostPort(t.local)
	if err != nil {
		return "", err
	}
	share, user, pass := t.share, t.user, t.pass
	uid, gid := os.Getuid(), os.Getgid()
	if u, g, ok := resolveDropTarget(os.Geteuid(), uid, gid, os.Getenv("SUDO_UID"), os.Getenv("SUDO_GID")); ok {
		uid, gid = u, g
	}
	// No vers=: the dialect is negotiated, the highest the helper's server
	// offers.
	opts := fmt.Sprintf("ip=%s,port=%s,user=%s,pass=%s,uid=%d,gid=%d,file_mode=0664,dir_mode=0775,noperm,nobrl",
		host, port, user, pass, uid, gid)
	// Through the descriptor of the directory just judged (openMountpoint),
	// which is what "the same directory" means to the kernel: /proc/self/fd/N
	// is that inode, whatever the path names by now. nosuid and nodev because
	// the volume is the cluster's: nothing in it gains a privilege here.
	dir, err := openMountpoint(path, uid)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	if err := unix.Mount("//"+host+"/"+share, fmt.Sprintf("/proc/self/fd/%d", dir.Fd()), "cifs", unix.MS_NOSUID|unix.MS_NODEV, opts); err != nil {
		if errors.Is(err, unix.ENODEV) {
			return "", errors.New("the cifs filesystem is not available in this kernel (modprobe cifs, or install the kernel's extra modules)")
		}
		if errors.Is(err, unix.EPERM) {
			return "", errors.New("mount(2) refused: plug needs cap_sys_admin (re-run the install one-liner)")
		}
		return "", err
	}
	return path, nil
}

func unmountSMBShare(path string) error {
	if !mountedAt(path) {
		return nil
	}
	// UMOUNT_NOFOLLOW: what is unmounted is what sits at the path, never
	// something a link put there since points at.
	if err := unix.Unmount(path, unix.UMOUNT_NOFOLLOW); err != nil {
		// Busy: detach lazily, so the path is free now and the mount goes when
		// its last user does.
		if err2 := unix.Unmount(path, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW); err2 != nil {
			return fmt.Errorf("%v; lazy: %v", err, err2)
		}
	}
	return nil
}

// unmountOrphanSMB unmounts what a dead session left as any other share: a
// plain unmount, detached when refused. Not forced: on CIFS a forced unmount
// whose server is gone waits on that server, where the plain one does not.
func unmountOrphanSMB(path string) error { return unmountSMBShare(path) }

func mountedAt(path string) bool {
	var st, parent syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		return errors.Is(err, syscall.ENOTCONN) || errors.Is(err, syscall.EIO) || errors.Is(err, unix.EHOSTDOWN)
	}
	if err := syscall.Lstat(path+"/..", &parent); err != nil {
		return false
	}
	return st.Dev != parent.Dev
}

// orphanUnmountBound: CIFS gives up in seconds; the sweep waits for it.
const orphanUnmountBound = 0
