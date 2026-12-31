package main

import (
	"os"
	"path/filepath"
	"time"
)

// A cached core no session has launched for this long leaves the store the
// next time a new one is downloaded.
//
// The store used to grow by one directory per version ever met, and only
// `plug prune` or an uninstall shrank it. prune asks every cluster which
// version it runs: exact, and right for a command someone types, but a launch
// has no round trips to spend on that. This is the answer for the launch path,
// where nothing is asked: what a session launched lately stays, the rest goes.
// Being wrong costs one download from the agent that serves that version,
// which is where the core came from in the first place.
const coreUnusedAfter = 30 * 24 * time.Hour

// coreMarkEvery is how old a mark gets before a launch writes it again. The
// rule counts in days, so one write a day is all it needs: every other launch
// only reads the mark's age. A var so a test need not wait a day; never
// reassigned outside tests.
var coreMarkEvery = 24 * time.Hour

// coreMarkName is the file, beside a cached core, whose modification time is
// when a session last ran that core. It is empty: only its date is read.
const coreMarkName = "last-used"

// coreLastUsed reads the mark of the core in dir. No mark (or something that
// is not a plain file under that name) is "nothing says", never "long ago".
func coreLastUsed(dir string) (time.Time, bool) {
	fi, err := os.Lstat(filepath.Join(dir, coreMarkName))
	if err != nil || !fi.Mode().IsRegular() {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}

// coreIsStale is the rule, and only the rule, so that it can be tested to the
// second: unused for MORE than coreUnusedAfter.
func coreIsStale(lastUsed, now time.Time) bool {
	return now.Sub(lastUsed) > coreUnusedAfter
}

// markCoreUsed notes that the core in dir runs a session now, unless a mark
// young enough already says so.
func markCoreUsed(dir string) {
	if used, ok := coreLastUsed(dir); ok && time.Since(used) < coreMarkEvery {
		return
	}
	writeCoreMark(dir)
}

// writeCoreMark dates the core in dir as used now.
//
// The mark is REPLACED, never opened: removed, then created with O_EXCL. On
// Linux the store is inside the user's own tree and plug can be running as
// root under sudo, so a `last-used` planted there as a link must not send a
// write, or a date, to the file it names. Removing takes the link itself, and
// an exclusive create refuses to go through one.
//
// Best effort: a core that could not be marked is a core kept a little less
// long, and the launch it belongs to has nothing to say about that.
func writeCoreMark(dir string) {
	mark := filepath.Join(dir, coreMarkName)
	_ = os.Remove(mark)
	f, err := os.OpenFile(mark, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return
	}
	_ = f.Close()
}

// keepCoreMarked marks the core in dir as used for as long as the session it
// runs lasts, and returns what stops it.
//
// A session can outlast the thirty days by itself: a shell left open on one
// cluster while the work moved to another. Its core is in use the whole time,
// and what it does later goes through its own file (starting the macOS daemon
// again, offering an update). The launcher lives exactly as long as the core
// it started, so it is the one that says so, and it does for any core,
// whatever its version.
func keepCoreMarked(dir string) (stop func()) {
	every := coreMarkEvery
	done, gone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gone)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				writeCoreMark(dir)
			case <-done:
				return
			}
		}
	}()
	// Waits for the goroutine: once stop has returned, nothing writes there.
	return func() { close(done); <-gone }
}

// pruneUnusedCores removes the cached cores no session has launched for
// coreUnusedAfter. Never the one named keep: this launch is about to run it.
//
// Called when a new core has just been written, and only then: that is the one
// moment the store grows, so it is the one moment it needs trimming, and a
// launch served from the cache pays nothing for it.
//
// The caller has passed guardStorePath on a directory of this store, which is
// what vouches for the store's own path. What is removed is a direct child of
// it, a real directory (a link is not one to ReadDir) under a name plug itself
// could have given: nothing else in there is plug's to remove.
//
// A core with no mark was cached by a plug that did not write them. Nothing
// says when it last ran, so it is marked now and judged from today: the first
// purge after an update removes nothing that was in use the day before.
func pruneUnusedCores(keep string) {
	store := versionsDir()
	entries, err := os.ReadDir(store)
	if err != nil {
		return
	}
	now := time.Now()
	removed, freed := 0, int64(0)
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keep || !safeVersionRe.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(store, e.Name())
		used, marked := coreLastUsed(dir)
		if !marked {
			writeCoreMark(dir)
			continue
		}
		if !coreIsStale(used, now) {
			continue
		}
		size := dirSize(dir)
		// Windows refuses to delete a binary that is running: a session older
		// than its own mark. It stays, and goes with a later purge.
		if os.RemoveAll(dir) != nil {
			continue
		}
		removed++
		freed += size
	}
	if removed > 0 {
		info("removed %d cached core(s) no session had launched for %d days (%s)",
			removed, int(coreUnusedAfter/(24*time.Hour)), humanBytes(freed))
	}
}
