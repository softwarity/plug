package main

import (
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/softwarity/plug/cli/internal/tun"
)

func uninstallNeeds() string { return "" }

// stopDatapathForUninstall stops the daemon that holds the datapath, the way
// `plug down` does and with the same warning, then waits for it to be gone:
// it runs from the core this command is about to delete, and its teardown is
// what hands the system resolver back. A resolver a dead daemon left pointed
// at plug is restored too, so that nothing of plug's answers for the machine
// once plug is gone.
func stopDatapathForUninstall() bool {
	if tun.DaemonAlive(globalKey) {
		if m := downStrandsSessions(liveSessions()); m != "" {
			info("%s", m)
		}
		pid := tun.DaemonPID(globalKey)
		if pid == 0 {
			info("a plug daemon is running and did not record its pid: it stops with its last session, or at the next restart")
			return false
		}
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			info("could not stop the plug daemon (pid %d): %v", pid, err)
			return false
		}
		deadline := time.Now().Add(daemonStopWait)
		for tun.DaemonAlive(globalKey) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if tun.DaemonAlive(globalKey) {
			info("the plug daemon (pid %d) has not stopped after %s: it stops with its last session, or at the next restart", pid, daemonStopWait)
			return false
		}
		info("stopped the plug daemon")
	}
	repairOrphanResolver()
	return true
}

func removeOwnBinary(path string) error { return os.Remove(path) }

// The installer writes nothing outside the home, the bin directory and the
// core store, which have their own steps.
func installTraces() func() bool { return func() bool { return true } }
