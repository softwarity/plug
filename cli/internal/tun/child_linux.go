//go:build linux

package tun

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// runChild runs cmdArgs with our stdio, forwarding INT/TERM, and returns its exit
// code. When privResolv is set it launches the child in a fresh MOUNT namespace
// (CLONE_NEWNS) and, via the NsShimVerb re-exec, bind-mounts privResolv over
// /etc/resolv.conf THERE, so only the child resolves through plug and the global
// /etc/resolv.conf is never touched (concurrent `plug` runs stay isolated).
func runChild(cmdArgs []string, privResolv string) (int, error) {
	var child *exec.Cmd
	if privResolv != "" {
		child = exec.Command(shimPath(), append([]string{NsShimVerb, privResolv}, cmdArgs...)...)
		child.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS}
	} else {
		// No private resolv.conf to bind, so no re-exec through NsShimVerb - and
		// that shim is where the AMBIENT capability set was being cleared. Which
		// meant this branch handed the user's command whatever the launcher had
		// raised so it would survive exec'ing a downloaded core: CAP_SYS_ADMIN,
		// CAP_NET_ADMIN, CAP_NET_BIND_SERVICE. Not hypothetical - anything that
		// makes the private resolv.conf fail to be created (an unwritable or
		// invalid TMPDIR is enough) lands here, and the session then runs `npm
		// run dev` with the capabilities plug holds.
		//
		// Cleared in THIS process, before starting the child, on purpose. Ambient
		// caps only exist to cross an exec; dropping them takes nothing away from
		// the permitted or effective set this process still holds, and the TUN
		// device is long since open by the time a command is run. The shim branch
		// above must NOT do this: it re-execs plug itself, which needs them to
		// cross that exec, and clears them on the far side once its mounts are
		// done.
		clearAmbientCaps()
		child = exec.Command(cmdArgs[0], cmdArgs[1:]...)
		child.Env = CommandEnviron(nil)
	}
	return waitChild(child)
}

// shimPath names this binary for its own re-execution in the child's mount
// namespace, and what carries the privilege across that exec decides how.
//
// A core the launcher downloaded holds its capabilities in the AMBIENT set,
// which crosses an exec by itself: it is named by /proc/self/exe, the running
// image, never by its path in the store, which the user can write. That core
// runs from a descriptor the launcher verified (coreexec_linux.go) precisely
// so that what sits at its path is never what runs, and executing the path
// here, capabilities in hand, was the same gap one exec later.
//
// A launcher that runs the session itself (the cluster is at its own version)
// holds FILE capabilities, which the kernel grants again at the exec, from the
// file, and only to a file reached through a mount of the CURRENT namespace:
// a mount reached through a /proc link from another namespace is foreign, and
// treated as nosuid. The child is cloned into a fresh mount namespace, where
// /proc/self/exe leads to the mount of the one it came from: the shim came up
// with no capability at all and could not make its own mount. That binary is
// named by its path, as it always was. A file swapped in at that path carries
// no capability and is run with none.
func shimPath() string {
	if ambientCap(capSysAdmin) {
		return "/proc/self/exe"
	}
	if self, err := os.Executable(); err == nil {
		return self
	}
	return "/proc/self/exe"
}

// ambientCap reports whether c is in this thread's ambient set.
func ambientCap(c uintptr) bool {
	set, err := unix.PrctlRetInt(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_IS_SET, c, 0, 0)
	return err == nil && set == 1
}
