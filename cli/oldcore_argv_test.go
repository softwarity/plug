package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// diesEnv names the case a copy of this test binary must run: the paths that
// end in fatal leave the process, so they are run in one of their own.
const diesEnv = "PLUG_TEST_DIES"

// inACopy runs the calling test again in a copy of the test binary, with the
// case named, and returns what it printed and its exit status.
func inACopy(t *testing.T, which string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), diesEnv+"="+which)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("the copy did not run: %v", err)
		}
		code = ee.ExitCode()
	}
	return string(out), code
}

// A flag written alone crosses to a core from before the equals form as it
// was written: on that core's line it is followed by -c or -s, never by the
// command, so the command is never taken for its list, whatever it looks
// like. A launcher on a machine that talks to an older cluster runs exactly
// this, and it must not be refused.
func TestABareFlagCrossesToAnOlderCoreAsWritten(t *testing.T) {
	for _, command := range [][]string{
		{"/usr/bin/env", "node", "app.js"},
		{"R", "script.R"},
		{"npm", "start"},
	} {
		for _, o := range []options{
			{client: true, noMount: true, noEnv: true},
			{exposes: []string{"api:80:3000"}, noMount: true, noEnv: true},
			{client: true, noMount: true},
			{exposes: []string{"api:80:3000"}, noEnv: true},
		} {
			argv := encodeCoreArgv(o, command, false)
			lead, rest, err := stripLeadingAll(argv)
			if err != nil {
				t.Fatalf("%v: %v", argv, err)
			}
			if !reflect.DeepEqual(rest, command) {
				t.Errorf("%v: the command reads %v, want %v", argv, rest, command)
			}
			if lead.noMount != o.noMount || lead.noMountList != "" {
				t.Errorf("%v: --no-mount reads as %v with list %q", argv, lead.noMount, lead.noMountList)
			}
			if o.noEnv && (!lead.policy.off || len(lead.policy.drop) != 0) {
				t.Errorf("%v: --no-env reads as %+v, want everything off", argv, lead.policy)
			}
			// And on the line itself, what follows the flag is an option.
			for i, w := range argv {
				if (w == "--no-mount" || w == "--no-env") && (i+1 >= len(argv) || !strings.HasPrefix(argv[i+1], "-")) {
					t.Errorf("%v: %s is followed by a word an older core could take for its list", argv, w)
				}
			}
		}
	}
}

// A list an older core would not take for one is refused before anything
// connects: that core would project, or mount, everything, and run the list
// as the command. A list it does read crosses as a word of its own.
func TestAnOlderCoreIsNotHandedAListItWouldRunAsTheCommand(t *testing.T) {
	switch os.Getenv(diesEnv) {
	case "env":
		encodeCoreArgv(options{client: true, noEnv: true, noEnvList: "http_proxy,no_proxy"}, []string{"npm", "start"}, false)
		fmt.Println("SURVIVED")
		return
	case "mount":
		encodeCoreArgv(options{client: true, noMount: true, noMountList: "data"}, []string{"npm", "start"}, false)
		fmt.Println("SURVIVED")
		return
	case "read":
		argv := encodeCoreArgv(options{client: true, noEnv: true, noEnvList: "DB_URL,API_KEY", noMount: true, noMountList: "/data,/logs"}, []string{"npm", "start"}, false)
		fmt.Println("SURVIVED " + strings.Join(argv, " "))
		return
	case "new":
		// A core that reads the equals form takes any list: nothing to refuse.
		argv := encodeCoreArgv(options{client: true, noEnv: true, noEnvList: "http_proxy,no_proxy", noMount: true, noMountList: "data"}, []string{"npm", "start"}, true)
		fmt.Println("SURVIVED " + strings.Join(argv, " "))
		return
	}
	for which, flag := range map[string]string{"env": "--no-env", "mount": "--no-mount"} {
		out, code := inACopy(t, which)
		if code != 1 || strings.Contains(out, "SURVIVED") {
			t.Errorf("%s: exit %d, want the line refused:\n%s", which, code, out)
		}
		for _, want := range []string{flag, "plug update", "predates plug"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: the refusal does not say %q:\n%s", which, want, out)
			}
		}
	}
	if out, code := inACopy(t, "read"); code != 0 || !strings.Contains(out, "SURVIVED") ||
		!strings.Contains(out, "--no-mount /data,/logs") || !strings.Contains(out, "--no-env DB_URL,API_KEY") {
		t.Errorf("lists an older core reads were not handed to it as words of their own (exit %d):\n%s", code, out)
	}
	if out, code := inACopy(t, "new"); code != 0 || !strings.Contains(out, "--no-env=http_proxy,no_proxy") || !strings.Contains(out, "--no-mount=data") {
		t.Errorf("a core that reads the equals form was refused a list (exit %d):\n%s", code, out)
	}
}

// A line written the old way stops before anything connects, with the form to
// write: the two fatal calls of parseArgs, which the test of the message
// alone does not reach.
func TestParseArgsStopsOnAListWrittenTheOldWay(t *testing.T) {
	switch os.Getenv(diesEnv) {
	case "mount":
		parseArgs([]string{"-c", "--no-mount", "/data,/logs", "npm", "start"})
		fmt.Println("SURVIVED")
		return
	case "env":
		parseArgs([]string{"-s", "api:80:3000", "--no-env", "DB_URL,API_KEY", "npm", "start"})
		fmt.Println("SURVIVED")
		return
	}
	for which, want := range map[string]string{"mount": "--no-mount=/data,/logs", "env": "--no-env=DB_URL,API_KEY"} {
		out, code := inACopy(t, which)
		if code != 1 || strings.Contains(out, "SURVIVED") || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d, want the line stopped with %q:\n%s", which, code, want, out)
		}
	}
}

// The equals form of -s, forwarded as typed by a launcher that does not know
// it, is read by the core like the two words it stands for.
func TestTheCoreReadsServeWrittenWithAnEqualsSign(t *testing.T) {
	lead, rest, err := stripLeadingAll([]string{"--serve=api:80:3000", "--serve=web:8080:3001", "--no-env=", "npm", "start"})
	if err != nil {
		t.Fatal(err)
	}
	if len(lead.specs) != 2 || lead.specs[0].Name != "api" || lead.specs[1].Name != "web" || lead.client {
		t.Errorf("specs = %+v, client = %v", lead.specs, lead.client)
	}
	if !lead.policy.off || strings.Join(rest, " ") != "npm start" {
		t.Errorf("policy %+v, command %v", lead.policy, rest)
	}
	if _, _, err := stripLeadingAll([]string{"--serve=not a mapping", "true"}); err == nil {
		t.Error("a mapping that does not parse went through")
	}
}

// What can be started: a file somebody may execute. A file that exists and
// cannot be run is not a command, so after --no-mount it is a list written
// the old way, and the line says so instead of failing on "permission denied"
// once the session is up.
func TestAFileThatCannotBeStartedIsNotACommand(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "ca-certificates.crt")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !runnable(executable(t, "node")) {
		t.Error("a file that can be executed is not taken for a command")
	}
	if runnable(dir) {
		t.Error("a directory is taken for a command")
	}
	if runnable(filepath.Join(dir, "nowhere")) {
		t.Error("a path that does not exist is taken for a command")
	}
	if runtime.GOOS == "windows" {
		// No such bit there: a file is started by what its name ends with.
		if !runnable(plain) {
			t.Error("a file is not taken for a command on Windows")
		}
		return
	}
	if runnable(plain) {
		t.Error("a file nobody may execute is taken for a command")
	}
	if got := oldListForm("--no-mount", plain, looksLikePathList); !strings.Contains(got, "--no-mount="+plain) {
		t.Errorf("a list written the old way, naming a file that exists, was not corrected: %q", got)
	}
}
