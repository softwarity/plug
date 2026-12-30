//go:build windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/softwarity/plug/cli/internal/tun"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// uninstallNeeds says what this shell cannot do, before anything is asked or
// removed. The service was created from an elevated shell (the installer's one
// admin step), it runs plug.exe as SYSTEM out of a directory only
// administrators may write since then (protectServiceBinary), and neither can
// be undone without the same elevation. Without a service nothing here needs
// it: the install is the user's own files.
func uninstallNeeds() string {
	return uninstallNeedsWith(serviceInstalled(), windows.GetCurrentProcessToken().IsElevated())
}

func uninstallNeedsWith(serviceInstalled, elevated bool) string {
	if !serviceInstalled || elevated {
		return ""
	}
	return "plug's datapath service is installed, and removing it takes an elevated shell, once, as installing it did.\n" +
		"      Open Git Bash as Administrator and run:  plug uninstall\n" +
		"      Nothing was removed."
}

// serviceStopWait bounds the wait for the service to report it stopped: its
// teardown closes the tunnels and removes the adapter, a second or two.
const serviceStopWait = 20 * time.Second

// stopDatapathForUninstall stops the SCM service and deletes it. Stopped
// FIRST and waited for: a service deleted while it runs stays until it stops,
// and until then it holds plug.exe and wintun.dll, which the steps after this
// one remove.
func stopDatapathForUninstall() bool {
	m, err := mgr.Connect()
	if err != nil {
		if !serviceInstalled() {
			return true
		}
		info("could not reach the service manager to remove the datapath service (%v): run `plug remove-service` from an elevated shell", err)
		return false
	}
	defer m.Disconnect()
	s, err := m.OpenService(tun.ServiceName)
	if err != nil {
		return true // never installed, or removed already
	}
	defer s.Close()
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_, _ = s.Control(svc.Stop) // refused when it is stopping already, which is fine
		deadline := time.Now().Add(serviceStopWait)
		for time.Now().Before(deadline) {
			if st, err = s.Query(); err != nil || st.State == svc.Stopped {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if err == nil && st.State != svc.Stopped {
			info("the datapath service has not stopped after %s: Windows removes it once it has", serviceStopWait)
		}
	}
	if err := s.Delete(); err != nil {
		info("could not remove the datapath service (%v): run `plug remove-service` from an elevated shell", err)
		return false
	}
	info("removed the datapath service")
	return true
}

// removeOwnBinary deletes a plug binary, the one running this command
// included. Windows refuses to delete the image of a running process but lets
// it be MOVED, so that one is moved out of its directory, which can then go,
// and deleted a moment after this process has ended.
func removeOwnBinary(path string) error {
	err := os.Remove(path)
	if err == nil {
		return nil
	}
	self, serr := os.Executable()
	if serr != nil {
		return err
	}
	if r, rerr := filepath.EvalSymlinks(self); rerr == nil {
		self = r
	}
	if !strings.EqualFold(filepath.Clean(self), filepath.Clean(path)) {
		return err
	}
	aside := filepath.Join(os.TempDir(), fmt.Sprintf("plug-uninstalled-%d.exe", os.Getpid()))
	if merr := os.Rename(path, aside); merr != nil {
		return fmt.Errorf("%v; it is the plug running this command, and it could not be moved aside either: %v", err, merr)
	}
	deleteAfterExit(aside)
	return nil
}

// deleteAfterExit leaves a detached cmd.exe that waits a few seconds, then
// deletes path. The path travels in the environment and is read between
// quotes: a path cannot hold a quote, so nothing in it is read as a command.
// Best effort: what stays, if this fails, is one file in the temp directory.
func deleteAfterExit(path string) {
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	cmd := exec.Command(comspec)
	cmd.Env = append(os.Environ(), "PLUG_UNINSTALLED="+path)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `cmd.exe /d /c "ping -n 4 127.0.0.1 >nul & del /f /q "%PLUG_UNINSTALLED%""`,
		HideWindow:    true,
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err == nil {
		_ = cmd.Process.Release()
	}
}

// programDataDir is %ProgramData%\plug, the directory the service and the
// launchers share (the service's log, the markers of the live sessions, the
// host keys the service pinned).
func programDataDir() string {
	pd := os.Getenv("ProgramData")
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, "plug")
}

// installTraces is what the installer put outside the home, read NOW, while
// the binary is still where it was installed: the directory it was installed
// in is what the steps below remove, and by the time they run the binary has
// been moved out of it.
func installTraces() func() bool {
	dir := ""
	if self, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(self); err == nil {
			self = r
		}
		dir = filepath.Dir(self)
	}
	return func() bool { return removeInstallTraces(dir, programDataDir(), removeFromUserPath) }
}

// removeInstallTraces removes the driver's library and an update's leftover
// from dir, dir itself when it is plug's own and nothing else is in it, its
// PATH entry, and the directory shared with the service.
func removeInstallTraces(dir, shared string, unpath func(dir string) bool) bool {
	ok := true
	if dir != "" {
		for _, name := range []string{"wintun.dll", "plug.exe.old"} {
			p := filepath.Join(dir, name)
			if err := removeReleased(p); err == nil {
				info("removed %s", p)
			} else if !errors.Is(err, fs.ErrNotExist) {
				ok = false
				info("could not remove %s (%v): remove it by hand", p, err)
			}
		}
		// The directory only when it is the installer's own (...\Programs\plug):
		// a plug.exe someone dropped among other tools leaves their directory.
		if strings.EqualFold(filepath.Base(dir), "plug") {
			if err := removeReleased(dir); err == nil {
				info("removed %s", dir)
			} else if entries, rerr := os.ReadDir(dir); rerr == nil && len(entries) > 0 {
				info("left %s in place: it holds files plug did not put there", dir)
			} else if !errors.Is(err, fs.ErrNotExist) {
				ok = false
				info("could not remove %s (%v): remove it by hand", dir, err)
			}
		}
		if !unpath(dir) {
			ok = false
		}
	}
	if _, err := os.Stat(shared); err == nil {
		if err := os.RemoveAll(shared); err != nil {
			ok = false
			info("could not remove %s (%v): remove it by hand", shared, err)
		} else {
			info("removed %s", shared)
		}
	}
	return ok
}

// releaseWait bounds the wait for a file the stopped service still holds: the
// SCM reports a service stopped a moment before its process is gone, and until
// then the library it loaded cannot be deleted.
var releaseWait = 5 * time.Second

// removeReleased removes path, waiting a little for whoever holds it to let
// go. A path that is not there is its error at once, and so is a directory
// that holds something: neither is a matter of waiting.
func removeReleased(path string) error {
	deadline := time.Now().Add(releaseWait)
	for {
		err := os.Remove(path)
		if err == nil || errors.Is(err, fs.ErrNotExist) || time.Now().After(deadline) {
			return err
		}
		if entries, rerr := os.ReadDir(path); rerr == nil && len(entries) > 0 {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// removeFromUserPath takes dir out of the user's PATH, where the installer
// added it (HKCU\Environment, the value setx writes).
func removeFromUserPath(dir string) bool {
	return removeFromPathValue(registry.CURRENT_USER, `Environment`, "Path", dir)
}

// removeFromPathValue edits one registry value holding a PATH. Its type is
// kept (REG_EXPAND_SZ stays one, or the %VARIABLES% in the other entries
// would stop being expanded), and a value left empty is deleted, which is the
// state of a user who never had a PATH of their own.
func removeFromPathValue(root registry.Key, key, value, dir string) bool {
	k, err := registry.OpenKey(root, key, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return true // no such key: nothing of ours is in it
	}
	defer k.Close()
	cur, typ, err := k.GetStringValue(value)
	if err != nil {
		return true // no PATH of their own
	}
	next, was := pathWithout(cur, dir)
	if !was {
		return true
	}
	switch {
	case next == "":
		err = k.DeleteValue(value)
	case typ == registry.EXPAND_SZ:
		err = k.SetExpandStringValue(value, next)
	default:
		err = k.SetStringValue(value, next)
	}
	if err != nil {
		info("could not take %s out of your PATH (%v): remove it by hand", dir, err)
		return false
	}
	broadcastEnvironmentChange()
	info("removed %s from your PATH (a terminal already open keeps it until it is closed)", dir)
	return true
}

// broadcastEnvironmentChange tells the running programs the environment
// changed (WM_SETTINGCHANGE "Environment", what setx sends), so a terminal
// opened from now on no longer has the entry. Bounded: a window that does not
// answer must not hold the uninstall.
func broadcastEnvironmentChange() {
	const (
		hwndBroadcast   = 0xffff
		wmSettingChange = 0x001a
		smtoAbortIfHung = 0x0002
	)
	what, err := windows.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	send := windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")
	if send.Find() != nil {
		return
	}
	var result uintptr
	_, _, _ = send.Call(hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(what)),
		smtoAbortIfHung, 1000, uintptr(unsafe.Pointer(&result)))
}
