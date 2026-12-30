package main

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
)

// Legacy paths from the retired root-daemon design. `plug uninstall` removes
// them so anyone who tried the daemon can get back to a clean, rootless setup.
const (
	launchdLabel = "io.softwarity.plugd"
	launchdPlist = "/Library/LaunchDaemons/io.softwarity.plugd.plist"
	systemdUnit  = "/etc/systemd/system/plugd.service"
)

var leftoverFiles = []string{
	"/var/run/plug.sock",
	"/var/log/plugd.log",
	"/var/run/plugd-dns.json",
	"/var/run/plugd-resolv.backup",
}

// uninstallTargets is everything `plug uninstall` may delete, as paths. The
// verb builds it from this machine (machineTargets); a test builds one over a
// temporary tree, which is why it exists: the real list names
// /usr/local/bin/plug, and no test may come near it.
type uninstallTargets struct {
	plugDir  string   // ~/.plug: profiles, keys, and the core cache where it lives there
	stores   []string // the core stores outside plugDir (macOS keeps its own under /var/db)
	binaries []string // every place a plug binary may sit, the running one included
	legacy   []string // what the retired root daemon left
}

// uninstallSteps is what differs by OS, and what a test must not run for
// real: stopping the datapath's holder, unloading the retired daemon, removing
// a binary that may be the one running, and what the installer put outside
// the home. Each answers false when it left something behind, having named it.
type uninstallSteps struct {
	datapath     func() bool
	unloadLegacy func()
	removeBinary func(path string) error
	traces       func() bool
	root         func() bool
}

// uninstall removes everything plug ever installed: what holds the datapath
// (the macOS daemon, the Windows service), every plug binary it can locate and
// the cached versions (profiles in ~/.plug are kept unless the user opts to
// purge them). It runs ROOTLESS on Linux and macOS - plug is a rootless tool.
// Only the leftovers of the retired root daemon need `sudo plug uninstall`,
// and only if they actually still exist on this machine. On Windows the
// service was created from an elevated shell, once, and is removed from one.
func uninstall(args []string) {
	purge, asked := false, false
	for _, a := range args {
		switch a {
		case "--purge":
			purge, asked = true, true
		case "--keep-config", "--keep":
			purge, asked = false, true
		}
	}

	// Before anything is asked or removed: a shell that cannot finish the job
	// is told so, and the machine is left as it was. Half an uninstall, with
	// plug gone from the PATH and its service still there, is worse than none.
	if why := uninstallNeeds(); why != "" {
		fatal("%s", why)
	}

	home := realUserHome()
	plugDir := filepath.Join(home, ".plug")
	// Guarded like every other privileged touch of a user path, and it was the
	// one place that was not. uninstall runs at euid 0 on macOS and deletes trees
	// derived from realUserHome, which falls back to $HOME: a value the caller
	// sets. Every other site that writes as root under a user path asks this
	// question first (writeProfile, setProfileKey, saveUpdateState, markServed,
	// writeKeyPair, dialTunnel); deleting is not the one operation where it stops
	// mattering.
	for _, dir := range uninstallGuarded(home) {
		guardUserPath(dir)
	}
	if !asked && hasProfiles(plugDir) {
		purge = promptPurge()
	}
	if !runUninstall(machineTargets(home, plugDir), machineSteps(), purge) {
		// What stayed was named above; a script that only reads the status
		// must not take a machine with plug still on it for a clean one.
		os.Exit(1)
	}
}

// uninstallGuarded is what must be the user's own before anything under it is
// deleted with root's privilege: the config tree, and the DIRECTORY the
// installer puts the binary in.
//
// The directory, not the binary. On macOS the installer hands the binary to
// root (the setuid helper), so its owner is never the user: guarded itself, it
// was refused every time, and `plug uninstall` removed nothing on a Mac from
// the day the guard was put there. What the guard is for is the directory: an
// unlink acts on the directory's entry, and a $HOME whose .local/bin leads
// into somebody else's tree is what would make this command remove a file
// that is not plug's.
func uninstallGuarded(home string) []string {
	return []string{filepath.Join(home, ".plug"), filepath.Join(home, ".local", "bin")}
}

// machineTargets is the real list, read off this machine.
func machineTargets(home, plugDir string) uninstallTargets {
	t := uninstallTargets{plugDir: plugDir}
	for _, d := range []string{versionsDir(), legacyVersionsDir()} {
		if d == "" || d == filepath.Join(plugDir, "versions") {
			continue // that one goes with the config
		}
		t.stores = append(t.stores, d)
	}
	t.binaries = []string{
		filepath.Join(home, ".local", "bin", "plug"),
		"/usr/local/bin/plug",
		"/opt/homebrew/bin/plug",
	}
	if self, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(self); err == nil {
			t.binaries = append(t.binaries, r)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(plugDir, "versions")); err == nil {
		for _, e := range entries {
			t.binaries = append(t.binaries, filepath.Join(plugDir, "versions", e.Name(), "plug"))
		}
	}
	t.legacy = append([]string{launchdPlist, systemdUnit}, leftoverFiles...)
	return t
}

func machineSteps() uninstallSteps {
	return uninstallSteps{
		datapath:     stopDatapathForUninstall,
		unloadLegacy: unloadLegacyDaemon,
		removeBinary: removeOwnBinary,
		traces:       installTraces(),
		root:         func() bool { return os.Geteuid() == 0 },
	}
}

// runUninstall does the removal and says how it went, in one word for the
// whole of it: every step that leaves something behind names it, and the last
// line then says "except what is named above" rather than "uninstalled". It
// used to say the latter whatever a step had just reported.
func runUninstall(t uninstallTargets, s uninstallSteps, purge bool) bool {
	complete := true

	// 1. What holds the datapath, BEFORE the files it runs from: a daemon left
	// running keeps serving sessions out of a binary that is no longer there
	// (and, on Windows, keeps that binary locked).
	if !s.datapath() {
		complete = false
	}

	// 2. Legacy root daemon (retired). plug is rootless now, so this only
	// matters for someone who tried the old daemon - and needs root only if the
	// leftovers actually exist.
	if !cleanupLegacyDaemon(t.legacy, s) {
		complete = false
	}

	// 3. the core store, BEFORE the binaries. Where it belongs to root, plug is
	// the only thing that may delete it - and plug is what we are about to
	// remove. The other order leaves a root-owned directory behind and demands
	// exactly the sudo this whole arrangement exists to avoid.
	for _, d := range t.stores {
		if err := os.RemoveAll(d); err != nil {
			complete = false
			info("could not remove the core store at %s (%v) - remove it by hand", d, err)
		} else if _, err := os.Stat(filepath.Dir(d)); err == nil {
			os.Remove(filepath.Dir(d)) // only if now empty; harmless otherwise
			info("removed the core store at %s", d)
		}
	}

	// 4. every plug binary we can locate
	if !removeBinaries(t.binaries, s.removeBinary) {
		complete = false
	}

	// 5. what the installer put outside the home (Windows: the driver's
	// library, its own directory, the PATH entry, the service's directory)
	if !s.traces() {
		complete = false
	}

	// 6. profiles / config. Said as it went: a tree that could not be removed
	// (a file root left there, a mount still under it) is named, rather than
	// announced as gone while it is still on disk.
	if purge {
		if err := os.RemoveAll(t.plugDir); err != nil {
			complete = false
			info("could not remove all of %s (%v): remove what is left by hand", t.plugDir, err)
		} else {
			info("removed all config in %s", t.plugDir)
		}
	} else {
		if err := os.RemoveAll(filepath.Join(t.plugDir, "versions")); err != nil {
			complete = false
			info("kept your profiles in %s, but could not clear its cache (%v): remove %s by hand",
				t.plugDir, err, filepath.Join(t.plugDir, "versions"))
		} else {
			info("kept your profiles in %s (cache cleared)", t.plugDir)
		}
	}

	if complete {
		info("plug uninstalled.")
	} else {
		info("plug uninstalled, except what is named above.")
	}
	return complete
}

// cleanupLegacyDaemon removes the retired root daemon and its files - but only
// if any are actually present, and only escalates when needed. On a normal
// rootless install there is nothing to do, so uninstall needs no root at all.
func cleanupLegacyDaemon(files []string, s uninstallSteps) bool {
	present := false
	for _, f := range files {
		if _, err := os.Stat(f); err == nil {
			present = true
			break
		}
	}
	if !present {
		return true // rootless install - nothing to clean, no sudo needed
	}
	if !s.root() {
		info("found leftovers from the old root daemon - remove them with:  sudo plug uninstall")
		return false
	}
	s.unloadLegacy()
	ok := true
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			ok = false
			info("could not remove %s (%v): remove it by hand", f, err)
		}
	}
	if ok {
		info("removed the old root daemon and its files")
	}
	return ok
}

// unloadLegacyDaemon tells the system to let go of the retired daemon, as
// root: the unit or the plist is still loaded while its file is deleted.
func unloadLegacyDaemon() {
	switch runtime.GOOS {
	case "darwin":
		exec.Command("launchctl", "bootout", "system/"+launchdLabel).Run()
		os.Remove(launchdPlist)
	case "linux":
		exec.Command("systemctl", "disable", "--now", "plugd").Run()
		os.Remove(systemdUnit)
		exec.Command("systemctl", "daemon-reload").Run()
	}
}

// removeBinaries removes every candidate that exists, once each, and names
// the one it could not: a binary still on the PATH after "plug uninstalled."
// is the first thing its owner would find.
func removeBinaries(candidates []string, remove func(string) error) bool {
	ok := true
	seen := map[string]bool{}
	for _, p := range candidates {
		if seen[p] {
			continue
		}
		seen[p] = true
		// Lstat: a link whose target is already gone is still a plug on the PATH.
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		if err := remove(p); err != nil {
			ok = false
			info("could not remove %s (%v): remove it by hand", p, err)
			continue
		}
		info("removed %s", p)
	}
	return ok
}

func hasProfiles(plugDir string) bool {
	entries, err := os.ReadDir(plugDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".conf") {
			return true
		}
	}
	return false
}

// promptPurge asks before deleting the profiles. The device comes from
// openTerminal, never from a literal: on Windows /dev/tty does not exist, so
// this used to keep the profiles on every console there without ever asking.
func promptPurge() bool {
	tty, err := openTerminal()
	if err != nil {
		info("keeping your profiles (no terminal to ask; use --purge to remove)")
		return false
	}
	defer tty.Close()
	ans := prompt(bufio.NewReader(tty), "Also delete your saved profiles in ~/.plug? (y/N)", "n")
	return strings.EqualFold(ans, "y")
}

// realUserHome resolves the invoking user's home even under sudo (SUDO_USER).
func realUserHome() string {
	if su := os.Getenv("SUDO_USER"); su != "" {
		if u, err := user.Lookup(su); err == nil && u.HomeDir != "" {
			return u.HomeDir
		}
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

// pathWithout is a ;-separated PATH value without dir, and whether dir was in
// it. Compared the way Windows compares paths: case does not count, nor does
// a trailing separator. Empty entries the value already had are kept as they
// are: this removes plug's entry and edits nothing else.
func pathWithout(list, dir string) (string, bool) {
	norm := func(p string) string {
		p = strings.TrimSpace(p)
		for len(p) > 3 && (strings.HasSuffix(p, "\\") || strings.HasSuffix(p, "/")) {
			p = p[:len(p)-1]
		}
		return strings.ToLower(p)
	}
	want := norm(dir)
	if want == "" {
		return list, false
	}
	var kept []string
	removed := false
	for _, e := range strings.Split(list, ";") {
		if norm(e) == want {
			removed = true
			continue
		}
		kept = append(kept, e)
	}
	if !removed {
		return list, false
	}
	return strings.Join(kept, ";"), true
}
