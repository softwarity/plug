package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The copies of a workload's files, where they are still made (the share could
// not be had, a Docker or Swarm agent, --dockerrun): a session temp holding the
// workload's Secrets in clear, removed when the session ends. A session that
// dies (a kill -9, a crash, a closed laptop lid that never woke the process)
// never gets there, and nothing else would ever remove it.
//
// So a copy's directory carries the PID of the session that made it
// (plug-files-p<pid>-…), and every session that projects a workload first
// removes those whose session is gone, as it unmounts the mounts a dead
// session left (sweepOrphanMounts). One made before the PID was in the name
// (plug-files-<random>) is removed once it is a week old: no session lasts
// that long, and nothing tells whose it is.

const (
	fileCopyPrefix    = "plug-files-"
	legacyCopyMaxAge  = 7 * 24 * time.Hour
	fileCopyPIDPrefix = fileCopyPrefix + "p"
)

// newFileCopyDir makes a fresh copy directory for this session, 0700.
func newFileCopyDir() (string, error) {
	sweepFileCopiesOnce()
	return os.MkdirTemp("", fileCopyPIDPrefix+strconv.Itoa(os.Getpid())+"-")
}

var fileCopiesSwept sync.Once

// sweepFileCopiesOnce removes, once per process, the copies dead sessions left
// in the temp directory.
func sweepFileCopiesOnce() {
	fileCopiesSwept.Do(func() {
		for _, d := range staleFileCopies(os.TempDir(), processAlive, time.Now()) {
			if os.RemoveAll(d) == nil {
				info("removed %s, a copy of a workload's files left by a session that died", d)
			}
		}
	})
}

// staleFileCopies lists the copy directories under tmp that no live session
// owns: a PID-tagged one whose process is gone, a legacy one older than
// legacyCopyMaxAge. Only directories (a link of that name is left alone), and
// never this process's own.
func staleFileCopies(tmp string, alive func(int) bool, now time.Time) []string {
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, fileCopyPrefix) || e.Type()&os.ModeType != os.ModeDir {
			continue
		}
		if rest, ok := strings.CutPrefix(name, fileCopyPIDPrefix); ok {
			pidStr, _, found := strings.Cut(rest, "-")
			pid, err := strconv.Atoi(pidStr)
			if found && err == nil && pid > 0 {
				if pid != os.Getpid() && !alive(pid) {
					out = append(out, filepath.Join(tmp, name))
				}
				continue
			}
		}
		// Before the PID was in the name: MkdirTemp's random digits only.
		if _, err := strconv.ParseUint(strings.TrimPrefix(name, fileCopyPrefix), 10, 64); err != nil {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > legacyCopyMaxAge {
			out = append(out, filepath.Join(tmp, name))
		}
	}
	return out
}
