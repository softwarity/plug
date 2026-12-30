//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Where plug narrows its own PATH (the setuid helper on macOS), a command is
// looked up where the person's shell would find it: a name only their PATH
// holds is still a command, not a list written the old way.
func TestACommandOnlyOnThePersonsPathIsStillACommand(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "R"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	savedNarrowed, savedUser := pathNarrowed, userPath
	t.Cleanup(func() { pathNarrowed, userPath = savedNarrowed, savedUser })
	t.Setenv("PATH", t.TempDir()) // plug's own, narrowed: R is not in it

	pathNarrowed, userPath = true, bin
	if !runnable("R") {
		t.Fatal("a command on the person's PATH is not found once plug narrowed its own")
	}
	o, cmd := parseArgs([]string{"-c", "--no-env", "R", "script.R"})
	if !o.noEnv || o.noEnvList != "" || !reflect.DeepEqual(cmd, []string{"R", "script.R"}) {
		t.Errorf("list=%q command=%v", o.noEnvList, cmd)
	}

	// And a name neither holds is not one, narrowed or not.
	userPath = t.TempDir()
	if runnable("R") {
		t.Error("a name no PATH holds is taken for a command")
	}
	if got := oldListForm("--no-env", "R", looksLikeKeyList); got == "" {
		t.Error("a list written the old way was taken for a command")
	}
}
