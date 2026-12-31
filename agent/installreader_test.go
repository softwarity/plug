package agent

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The installer's first command (blockReader), run by the shells a developer
// pipes it into. What it must keep: the installer runs once, whole, with the
// variables set after that line and the arguments the shell was given; and a
// bash that runs it from a file goes on reading that file, whatever its
// standard input holds.
func TestTheInstallerIsHandedToAShellThatReadsItInBlocks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the unix installer")
	}
	script := "#!/bin/sh\n" + blockReader + "\n" +
		"_name=demo\n" +
		"echo \"name=$_name args=$* bash=${BASH_VERSION:+yes}\"\n"
	file := filepath.Join(t.TempDir(), "install.sh")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat("/bin/dash")
	dash := statErr == nil
	ran := 0
	for _, sh := range []string{"/bin/sh", "/bin/bash", "/bin/dash"} {
		if _, err := os.Stat(sh); err != nil {
			continue
		}
		ran++
		is, err := exec.Command(sh, "-c", "echo ${BASH_VERSION:+yes}").Output()
		if err != nil {
			t.Fatalf("%s: %v", sh, err)
		}
		bash := strings.TrimSpace(string(is)) == "yes"

		// On a pipe: handed to dash when this shell is a bash and dash is there.
		piped := exec.Command(sh, "-s", "--", "one", "two")
		piped.Stdin = strings.NewReader(script)
		out, err := piped.CombinedOutput()
		want := "name=demo args=one two bash="
		if bash && !dash {
			want += "yes"
		}
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("%s reading the installer on a pipe: %q, %v; want %q, once", sh, out, err, want)
		}

		// From a file: this shell goes on with the file. Its standard input is
		// something else, and is not run in the installer's place.
		fromFile := exec.Command(sh, file, "one", "two")
		fromFile.Stdin = bytes.NewReader([]byte("echo this is not the installer\n"))
		out, err = fromFile.CombinedOutput()
		want = "name=demo args=one two bash="
		if bash {
			want += "yes"
		}
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("%s running the installer from a file: %q, %v; want %q", sh, out, err, want)
		}
	}
	if ran == 0 {
		t.Skip("no shell of the three on this machine")
	}
}
