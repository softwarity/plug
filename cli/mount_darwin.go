package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/softwarity/plug/cli/internal/tun"
	"golang.org/x/sys/unix"
)

// macOS mounts an SMB share with mount_smbfs, which ships with the system and
// needs no privilege: the mount belongs to the user who made it. So it is run
// AS THE USER, not as the setuid root plug is - the same drop the command
// gets (applyPrivDrop) - which is exactly what makes the mount the user's to
// read and the command's to write, and leaves nothing root-owned behind.
//
// What can still say "Operation not permitted" on a mount that succeeded is
// TCC: since Catalina a process only touches a NETWORK VOLUME if the app it
// runs under has that permission (System Settings > Privacy & Security >
// Files and Folders > Network Volumes). Terminal asks once; an app that never
// asked gets EPERM. Seen from a shell under an editor; plug names it right
// after mounting (doctor does not).

func mountSMBShare(t mountTarget, path string) (string, error) {
	if err := ensureMountpoint(path); err != nil {
		return "", err
	}
	host, port, err := net.SplitHostPort(t.local)
	if err != nil {
		return "", err
	}
	share, user, pass := t.share, t.user, t.pass
	if err := ensureLoopbackSMBConfig(host); err != nil {
		return "", err
	}
	// //user:pass@host:port/share - the password is hex, so it needs no
	// escaping, and it lives on this one short-lived command line only.
	target := fmt.Sprintf("//%s:%s@%s:%s/%s", url.PathEscape(user), pass, host, port, share)
	cmd := exec.Command("/sbin/mount_smbfs", "-N", target, path)
	applyPrivDrop(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	// Mounted; can this process, and so the command (same responsible app),
	// look inside? TCC decides that per APP, not per user, and answers EPERM
	// on a mount that is otherwise perfect, root included. The command would
	// then fail on every file it was pointed at: the mount is undone and the
	// session ends here, before anything is taken over, naming the app.
	if _, err := os.ReadDir(path); err != nil && errors.Is(err, syscall.EPERM) {
		_ = unmountSMBShare(path)
		return "", networkVolumesRefused()
	}
	return path, nil
}

// filesAndFoldersPane is System Settings' Privacy & Security > Files and
// Folders, where an app's Network Volumes switch is.
const filesAndFoldersPane = "x-apple.systempreferences:com.apple.preference.security?Privacy_FilesAndFolders"

// networkVolumesRefused is the refusal, for the app that holds the
// permission: the one plug was started from, which macOS hands its bundle
// identifier down to (__CFBundleIdentifier). The settings page is opened,
// as the user, when someone is at the terminal to see it.
func networkVolumesRefused() error {
	app := responsibleApp(os.Getenv("__CFBundleIdentifier"), os.Getenv("TERM_PROGRAM"))
	opened := ""
	if openFilesAndFolders() {
		opened = " (opened for you)"
	}
	return fmt.Errorf("%w for %s, so your command would find none of the workload's files.\n"+
		"      Turn on Network Volumes for %s under System Settings > Privacy & Security > Files and Folders%s,\n"+
		"      then run plug again; if it is still refused, quit %s and reopen it",
		errNetworkVolumes, app, app, opened, app)
}

// openFilesAndFolders opens that page, as the user, when someone is at the
// terminal to see it; a var so a test does not open it.
var openFilesAndFolders = func() bool {
	if !stderrIsTerminal() {
		return false
	}
	cmd := exec.Command("/usr/bin/open", filesAndFoldersPane)
	applyPrivDrop(cmd)
	return cmd.Run() == nil
}

// appNames are the apps plug is commonly run from, by bundle identifier.
var appNames = map[string]string{
	"com.apple.Terminal":        "Terminal",
	"com.googlecode.iterm2":     "iTerm",
	"dev.zed.Zed":               "Zed",
	"dev.zed.Zed-Preview":       "Zed Preview",
	"com.microsoft.VSCode":      "Visual Studio Code",
	"com.mitchellh.ghostty":     "Ghostty",
	"dev.warp.Warp-Stable":      "Warp",
	"net.kovidgoyal.kitty":      "kitty",
	"org.alacritty":             "Alacritty",
	"com.github.wez.wezterm":    "WezTerm",
	"com.jetbrains.intellij":    "IntelliJ IDEA",
	"com.jetbrains.intellij.ce": "IntelliJ IDEA CE",
	"com.jetbrains.goland":      "GoLand",
}

// responsibleApp names the app macOS asks about: its name and bundle
// identifier when known, the identifier alone otherwise, and, without one,
// what TERM_PROGRAM says or a description.
func responsibleApp(bundle, termProgram string) string {
	if bundle != "" {
		if n, ok := appNames[bundle]; ok {
			return n + " (" + bundle + ")"
		}
		return "the app " + bundle
	}
	switch termProgram {
	case "Apple_Terminal":
		return "Terminal"
	case "iTerm.app":
		return "iTerm"
	case "":
		return "the app you run plug from (Terminal, iTerm, your editor)"
	}
	return termProgram
}

// unmountSMBShare unmounts, trying umount first and diskutil after it: umount runs
// under the caller's TCC identity and may be refused where diskarbitrationd,
// which diskutil asks, is not.
func unmountSMBShare(path string) error {
	if !mountedAt(path) {
		return nil
	}
	if out, err := tun.HelperCommand("/sbin/umount", path).CombinedOutput(); err == nil {
		return nil
	} else if out2, err2 := tun.HelperCommand("/usr/sbin/diskutil", "unmount", path).CombinedOutput(); err2 != nil {
		return fmt.Errorf("%s; %s", strings.TrimSpace(string(out)), strings.TrimSpace(string(out2)))
	}
	return nil
}

// mountedAt reports whether something is mounted at path, read off the
// kernel's mount table with MNT_NOWAIT: no filesystem is asked anything. It
// used to stat the path and its parent, and a stat on an SMB mount whose
// server is gone (a session killed with its share up: the server was that
// session's own forward) does not fail, it waits in the kernel for smbfs to
// give up, about ten minutes, and no signal ends the wait. Every session after
// such a kill froze there, in the orphan sweep, before it served anything.
func mountedAt(path string) bool {
	want := realMountPath(path)
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil || n <= 0 {
		return false
	}
	buf := make([]unix.Statfs_t, n+16) // room for a mount made in between
	n, err = unix.Getfsstat(buf, unix.MNT_NOWAIT)
	if err != nil {
		return false
	}
	for _, s := range buf[:n] {
		if unix.ByteSliceToString(s.Mntonname[:]) == want {
			return true
		}
	}
	return false
}

// realMountPath is path as the mount table spells it: /var/folders is
// /private/var/folders there. Only the PARENT is resolved: resolving the
// mount point itself would stat it, the very call that hangs.
func realMountPath(path string) string {
	clean := filepath.Clean(path)
	if d, err := filepath.EvalSymlinks(filepath.Dir(clean)); err == nil {
		return filepath.Join(d, filepath.Base(clean))
	}
	return clean
}

// unmountOrphanSMB unmounts what a dead session left: its server died with
// it, so the unmount is forced (nothing to flush, nobody to tell), by the
// syscall, which does not stat the path first the way umount(8) does.
// umount and diskutil remain the fallback.
func unmountOrphanSMB(path string) error {
	if !mountedAt(path) {
		return nil
	}
	if err := unix.Unmount(realMountPath(path), unix.MNT_FORCE); err == nil {
		return nil
	}
	return unmountSMBShare(path)
}

// nsmbSection is what plug adds to the user's nsmb.conf, once, scoped to the
// loopback server every plug mount goes through. SMB multichannel is the one
// setting that has to be off there: after a reconnect (a tunnel blip, an
// agent restart) macOS re-negotiates and re-attaches the share fine, then
// its multichannel bookkeeping looks for the NIC behind 127.0.0.1, finds none
// ("smb2_mc_update_main_channel: could not find one of the nics", error 22)
// and drops the session it had just recovered - the mount goes with it. On
// one interface multichannel has nothing to offer anyway. Nothing else is
// touched, and a section for another server is never read for this one.
const nsmbSection = "\n# Added by plug (--mount): multichannel has no second NIC on loopback and\n" +
	"# kills a reconnected mount. Scoped to plug's own server; remove freely.\n" +
	"[%s]\nmc_on=no\n"

// nsmbConfPath is the REAL user's file: under sudo, HOME may be root's, and
// mount_smbfs runs as the user (applyPrivDrop), reading the user's own.
func nsmbConfPath() string {
	home := realUserHome()
	if home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "Preferences", "nsmb.conf")
}

// ensureLoopbackSMBConfig adds the section when the file does not carry it
// yet. The launcher holds root here, and this is the user's own configuration:
// it is read and rewritten through the store every such write goes through
// (openUserDir), in a directory proven theirs, so what is read is their file
// and what is written lands nowhere else.
func ensureLoopbackSMBConfig(server string) error {
	path := nsmbConfPath()
	if path == "" {
		return nil
	}
	land := linkLanding(path) // a dotfile kept elsewhere stays the configuration
	d, err := openUserDir(filepath.Dir(land), 0o700)
	if err != nil {
		return fmt.Errorf("cannot write %s (SMB multichannel must be off on loopback): %w", path, err)
	}
	defer d.Close()
	existing, _, err := d.read(filepath.Base(land))
	if err != nil {
		return fmt.Errorf("cannot read %s (SMB multichannel must be off on loopback): %w", path, err)
	}
	if hasNsmbSection([]byte(existing), server) {
		return nil
	}
	if len(existing) >= 1<<20 {
		// read stops there, and a rewrite would cut the user's file short.
		return fmt.Errorf("%s is too large for plug to add a section to: add [%s] with mc_on=no to it", path, server)
	}
	if err := d.writeBytes(filepath.Base(land), []byte(existing+fmt.Sprintf(nsmbSection, server)), 0o644); err != nil {
		return fmt.Errorf("cannot write %s (SMB multichannel must be off on loopback): %w", path, err)
	}
	return nil
}

// hasNsmbSection reports whether conf already has a [server] section.
func hasNsmbSection(conf []byte, server string) bool {
	for _, line := range strings.Split(string(conf), "\n") {
		if strings.TrimSpace(line) == "["+server+"]" {
			return true
		}
	}
	return false
}

// orphanUnmountBound: smbfs waits about ten minutes on a dead server.
const orphanUnmountBound = 10 * time.Second
