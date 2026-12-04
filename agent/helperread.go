package agent

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
)

// What a plug pod answers when the agent reads a workload THROUGH it. On
// Kubernetes the plug pod runs the workload's own image (workloadreader.go),
// which may have no `cat` and no `ls` (distroless), so the agent binary is
// brought into it and plays both. The agent execs `plug-agent cat <path>` and
// `plug-agent ls -1ApL <dir>` exactly where it would have exec'd `cat` and
// `ls` in the workload, and readMountedFiles, which reads their output, is the
// same code either way.

// agentBinary is where the agent binary sits in its own image: what the
// Docker and Swarm helpers run, and what a Kubernetes plug pod's init
// container copies from.
const agentBinary = "/usr/local/bin/plug-agent"

// plugBinDir is the emptyDir a Kubernetes plug pod mounts in the workload's
// image, plugBinVolume its name in the pod, and helperBinary the agent binary
// copied into it, which every exec into that pod runs. A directory of its own
// at the root, so no image's files are hidden by it and no workload mount
// is likely to want the same place.
const (
	plugBinDir    = "/.plug"
	plugBinVolume = "plug-bin"
	helperBinary  = plugBinDir + "/plug-agent"
)

// copySelf copies the binary at src to dst, executable by anyone: the plug
// pod's init container runs it to hand the agent binary to a container whose
// image has no shell to copy with. Written beside dst and renamed, so the
// container that runs dst never finds half a binary. plug-agent is static
// (CGO_ENABLED=0), so the copy runs in any image, scratch included.
func copySelf(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".plug-agent-*")
	if err != nil {
		return err
	}
	_, err = io.Copy(tmp, in)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// helperCopySelf is the argv mode: `plug-agent copy-self <dst>`.
func helperCopySelf(args []string, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: copy-self <destination>")
		return 2
	}
	self, err := os.Executable()
	if err == nil {
		err = copySelf(self, args[0])
	}
	if err != nil {
		fmt.Fprintf(stderr, "copy-self: %v\n", err)
		return 1
	}
	return 0
}

// helperCat writes each file to stdout, as cat does; a file it cannot read is
// said on stderr and the exit is non-zero, as cat's is.
func helperCat(paths []string, stdout, stderr io.Writer) int {
	code := 0
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			fmt.Fprintf(stderr, "cat: %v\n", err)
			code = 1
			continue
		}
		if _, err := io.Copy(stdout, f); err != nil {
			fmt.Fprintf(stderr, "cat: %s: %v\n", p, err)
			code = 1
		}
		f.Close()
	}
	return code
}

// helperLs is `ls -1ApL <dir>`, the one shape readMountedFiles asks for: one
// name per line, dot files included but not . and .., a slash after a
// directory, links followed (a mounted key is a link into ..data). A path
// that is a file answers with its own path, as ls does.
func helperLs(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: ls -1ApL <path>")
		return 2
	}
	dir := args[len(args)-1]
	st, err := os.Stat(dir)
	if err != nil {
		fmt.Fprintf(stderr, "ls: %v\n", err)
		return 2
	}
	if !st.IsDir() {
		fmt.Fprintln(stdout, dir)
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		fmt.Fprintf(stderr, "ls: %v\n", err)
		return 2
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		n := e.Name()
		if fi, err := os.Stat(filepath.Join(dir, n)); err == nil && fi.IsDir() {
			n += "/"
		}
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintln(stdout, n)
	}
	return 0
}

// imageEnvFile is where a plug pod keeps the environment its workload's
// IMAGE declares, and nothing else: an init container of the workload's image
// with no env or envFrom of the spec writes it there (helperEnvDump), and the
// agent reads it back to tell a variable the image set from one the spec set
// (imageOnlyPaths, envof.go). The spec's envFrom keys cannot be listed
// without reading a Secret, which the agent never does; the image's can.
const imageEnvFile = plugBinDir + "/image.env"

// helperEnvDump is the argv mode `plug-agent env-dump <file>`: this process's
// environment, NUL-separated as /proc/<pid>/environ has it, written beside the
// file and renamed. It never fails the pod it runs in: a plug pod whose init
// container could not write is still the clone it was started to be, and the
// agent only loses the one fact this file gives (it then reads the spec).
func helperEnvDump(args []string, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: env-dump <file>")
		return 0
	}
	var b []byte
	for _, kv := range os.Environ() {
		b = append(b, kv...)
		b = append(b, 0)
	}
	tmp := args[0] + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		fmt.Fprintf(stderr, "env-dump: %v\n", err)
		return 0
	}
	if err := os.Rename(tmp, args[0]); err != nil {
		fmt.Fprintf(stderr, "env-dump: %v\n", err)
		os.Remove(tmp)
	}
	return 0
}

// holdUntilStopped is the plug pod's whole process when it serves no volume:
// it does nothing but exist, so the kubelet resolves the workload's spec into
// it, until the pod is deleted.
func holdUntilStopped() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM, os.Interrupt)
	<-c
}
