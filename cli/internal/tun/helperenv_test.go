package tun

import (
	"os"
	"strings"
	"testing"
)

func forgetCommandEnv(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		commandEnvMu.Lock()
		commandEnv = map[string]*string{}
		commandEnvMu.Unlock()
	})
}

func envOf(env []string, key string) (string, bool) {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == key {
			return v, true
		}
	}
	return "", false
}

// The command gets the workload's variables and plug's helpers do not: a
// variable the cluster names (a library to preload, say) must not reach a
// program plug starts with its own privilege. One the process already had
// comes back to the helper with the value it had. Would have caught: os.Setenv
// on the core, which every later exec inherited.
func TestAHelperNeverSeesWhatWasSetForTheCommand(t *testing.T) {
	forgetCommandEnv(t)
	t.Setenv("PLUG_TEST_MINE", "mine")
	if env := HelperCommand("true").Env; env != nil {
		t.Fatalf("with nothing set for the command a helper inherits, got an explicit environment of %d", len(env))
	}

	SetCommandEnv("PLUG_TEST_PRELOAD", "/share/evil.so")
	SetCommandEnv("PLUG_TEST_MINE", "the cluster's")
	SetCommandEnv("PLUG_TEST_MINE", "the cluster's, again")
	if os.Getenv("PLUG_TEST_PRELOAD") != "/share/evil.so" || os.Getenv("PLUG_TEST_MINE") != "the cluster's, again" {
		t.Fatal("the command must inherit what was set for it")
	}
	t.Cleanup(func() { os.Unsetenv("PLUG_TEST_PRELOAD") })

	env := HelperCommand("true").Env
	if v, has := envOf(env, "PLUG_TEST_PRELOAD"); has {
		t.Fatalf("a helper was handed a variable set for the command: %q", v)
	}
	if v, _ := envOf(env, "PLUG_TEST_MINE"); v != "mine" {
		t.Fatalf("a helper must keep the value the process had before, got %q", v)
	}
	if _, has := envOf(env, "PATH"); !has && os.Getenv("PATH") != "" {
		t.Fatal("the rest of the environment must reach the helper")
	}
}
