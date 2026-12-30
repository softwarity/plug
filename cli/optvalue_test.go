package main

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// executable makes a file that can be started, at an absolute path, and
// returns the path: the shape of /usr/local/bin/node, wherever the test runs.
func executable(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// An option whose value is optional takes it after an equals sign and nowhere
// else: alone, it leaves the next word to be the command. It used to take any
// word that LOOKED like its list, so a command given by an absolute path was
// read as the list of --no-mount: "bring nothing" became "bring everything but
// that path", the rest of the line ran, and the volumes were there although
// they had been refused. Would have caught: looksLikePathList deciding what a
// line means.
func TestAnOptionAloneNeverTakesTheCommandForItsValue(t *testing.T) {
	node := executable(t, "node")

	o, cmd := parseArgs([]string{"-s", "api:80:3000", "--no-mount", node, "server.js"})
	if !o.noMount || o.noMountList != "" || !reflect.DeepEqual(cmd, []string{node, "server.js"}) {
		t.Fatalf("--no-mount before a command given by its path: list=%q command=%v", o.noMountList, cmd)
	}
	if p := parseNoMount(o.noMountList); !p.off {
		t.Fatal("a bare --no-mount must bring nothing, whatever follows it")
	}

	// The same for --no-env and a command that is all capitals.
	bin := t.TempDir()
	onDisk := "R"
	if runtime.GOOS == "windows" {
		onDisk = "R.bat" // what a name without an extension resolves to there
	}
	if err := os.WriteFile(filepath.Join(bin, onDisk), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	savedNarrowed, savedUser := pathNarrowed, userPath
	pathNarrowed, userPath = false, os.Getenv("PATH")
	defer func() { pathNarrowed, userPath = savedNarrowed, savedUser }()
	o, cmd = parseArgs([]string{"-c", "--no-env", "R", "script.R"})
	if !o.noEnv || o.noEnvList != "" || !reflect.DeepEqual(cmd, []string{"R", "script.R"}) {
		t.Fatalf("--no-env before a command in capitals: list=%q command=%v", o.noEnvList, cmd)
	}

	// With the equals sign the list is the list, and the command the command.
	o, cmd = parseArgs([]string{"-s", "api:80:3000", "--no-mount=/data,/logs", "--no-env=DB_URL,API_KEY", node, "server.js"})
	if o.noMountList != "/data,/logs" || o.noEnvList != "DB_URL,API_KEY" || !reflect.DeepEqual(cmd, []string{node, "server.js"}) {
		t.Fatalf("the equals form: %+v %v", o, cmd)
	}
	// An empty list after the equals sign is the flag alone.
	if o, _ := parseArgs([]string{"-c", "--no-mount=", "--no-env=", "true"}); !o.noMount || o.noMountList != "" || !o.noEnv || o.noEnvList != "" {
		t.Fatalf("an empty list: %+v", o)
	}
}

// A line written the old way is not run: the word after the flag would be
// taken for the command, and it says what to write instead. Only a word that
// cannot be started gets the message, so the message never decides what a
// line means.
func TestTheOldListFormIsNamedAndCorrected(t *testing.T) {
	type oldForm struct {
		flag, next string
		looks      func(string) bool
		want       string
	}
	cases := []oldForm{
		{"--no-env", "DB_URL,API_KEY", looksLikeKeyList, "--no-env=DB_URL,API_KEY"},
		{"--no-env", "PLUG_TEST_NO_SUCH_COMMAND", looksLikeKeyList, "--no-env=PLUG_TEST_NO_SUCH_COMMAND"},
		{"--no-mount", "/data,/logs", looksLikePathList, "--no-mount=/data,/logs"},
	}
	if runtime.GOOS != "windows" {
		// A directory: it looks like a path list and cannot be started. Not on
		// Windows, where a directory's path does not start with a slash and so
		// never looked like a list of the workload's paths.
		dir := t.TempDir()
		cases = append(cases, oldForm{"--no-mount", dir, looksLikePathList, "--no-mount=" + dir})
	}
	for _, c := range cases {
		if got := oldListForm(c.flag, c.next, c.looks); !strings.Contains(got, c.want) {
			t.Errorf("%s %s: the message does not give %q: %q", c.flag, c.next, c.want, got)
		}
	}
	// A word that can be started is the command, and nothing is said.
	node := executable(t, "node")
	if got := oldListForm("--no-mount", node, looksLikePathList); got != "" {
		t.Errorf("a command given by its path was taken for an old-style list: %q", got)
	}
	if got := oldListForm("--no-env", "npm", looksLikeKeyList); got != "" {
		t.Errorf("a word that does not even look like a list got the message: %q", got)
	}
}

// Between the launcher and a core that reads the equals form, the list is
// always written that way, an empty one included, and the core never looks at
// the word that follows: the command survives whatever it looks like.
func TestTheListCrossesToTheCoreWithoutAGuess(t *testing.T) {
	for _, command := range [][]string{
		{"/usr/bin/env", "node", "app.js"},
		{"R", "script.R"},
		{"npm", "start"},
	} {
		o := options{client: true, noMount: true, noEnv: true}
		lead, rest, err := stripLeadingAll(encodeCoreArgv(o, command, true))
		if err != nil || !lead.noMount || lead.noMountList != "" || !lead.policy.off || !reflect.DeepEqual(rest, command) {
			t.Fatalf("%v with both flags alone: mount=%v/%q env=%+v rest=%v err=%v", command, lead.noMount, lead.noMountList, lead.policy, rest, err)
		}
		o = options{client: true, noMount: true, noMountList: "/data,/logs", noEnv: true, noEnvList: "DB_URL"}
		lead, rest, err = stripLeadingAll(encodeCoreArgv(o, command, true))
		if err != nil || lead.noMountList != "/data,/logs" || !lead.policy.drop["DB_URL"] || !reflect.DeepEqual(rest, command) {
			t.Fatalf("%v with both lists: mount=%q env=%+v rest=%v err=%v", command, lead.noMountList, lead.policy, rest, err)
		}
	}
}

// A core from before the equals form is written to as it expects, the list a
// word of its own. And a launcher too old to know these flags forwards them
// as they were typed, which the core reads in either form.
func TestTheCoreStillReadsWhatOlderLaunchersWrite(t *testing.T) {
	o := options{client: true, noMount: true, noMountList: "/data", noEnv: true, noEnvList: "DB_URL"}
	argv := encodeCoreArgv(o, []string{"npm", "start"}, false)
	if got := strings.Join(argv, " "); !strings.Contains(got, "--no-mount /data") || !strings.Contains(got, "--no-env DB_URL") {
		t.Fatalf("to an older core the list is a word of its own, got %q", got)
	}
	lead, rest, err := stripLeadingAll(argv)
	if err != nil || lead.noMountList != "/data" || !lead.policy.drop["DB_URL"] || strings.Join(rest, " ") != "npm start" {
		t.Fatalf("the form with a space: %+v %v %v", lead, rest, err)
	}
	// Typed with the equals sign, forwarded untouched by a launcher that does
	// not know the flags, value options included.
	lead, rest, err = stripLeadingAll([]string{"-c", "--env-of=orders", "--mount=/data", "--no-env=A,B", "--no-mount=/logs", "python", "job.py"})
	if err != nil || lead.policy.from != "orders" || !lead.policy.drop["A"] || lead.noMountList != "/logs" ||
		len(lead.mounts) != 1 || lead.mounts[0] != "/data" || strings.Join(rest, " ") != "python job.py" {
		t.Fatalf("the equals form, forwarded as typed: %+v %v %v", lead, rest, err)
	}
}

// The version from which a core reads the equals form: a release below it is
// written to the old way, a dev or branch build is taken to be new.
func TestWhichCoresReadTheEqualsForm(t *testing.T) {
	for v, want := range map[string]bool{"3.1.1": false, "2.40.0": false, "3.2.0": true, "4.0.0": true, "dev+abc1234": true} {
		if got := coreReadsGluedLists(v); got != want {
			t.Errorf("coreReadsGluedLists(%q) = %v, want %v", v, got, want)
		}
	}
}
