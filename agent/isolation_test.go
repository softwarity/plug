package agent

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mainAsEnv makes a copy of this test binary BE the agent: it waits for its
// stdin to close, then runs Main with the command line the variable holds.
// What Main does to the whole process (how it ends, what a signal does to it)
// can only be seen on a process of its own.
const mainAsEnv = "PLUG_AGENT_TEST_MAIN_AS"

// TestMain keeps this suite off the machine it runs on.
//
// The agent finds its orchestrator at fixed places: the Docker socket, the pod's
// ServiceAccount, a lease directory under /tmp. A test that stands a fake in
// points those at the fake and puts them back. One that does not was left
// with the real ones, and on a workstation where Docker runs "no orchestrator
// in a unit test" was simply false: the sweeps under test listed the
// developer's own containers, and are written to DELETE the ones bearing
// plug's labels; the boot sweep emptied /tmp/plug-names, which a real agent on
// the same machine may be using. Nothing in a unit test should depend on what
// happens to be installed where it runs, so the defaults are moved here, once,
// to places that hold nothing.
func TestMain(m *testing.M) {
	if as := os.Getenv(mainAsEnv); as != "" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Args = append([]string{"plug-agent"}, strings.Fields(as)...)
		Main()
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "plug-agent-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot isolate the suite:", err)
		os.Exit(1)
	}
	dockerSock = filepath.Join(dir, "no-docker.sock")
	k8sSA = filepath.Join(dir, "no-serviceaccount")
	nameLeaseDir = filepath.Join(dir, "names")
	readerUseDir = filepath.Join(dir, "readers")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// The seam itself, so it cannot be removed quietly: outside a fake, the suite
// sees no Docker socket and no ServiceAccount, whatever the machine has.
func TestTheSuiteNeverReachesTheMachinesOwnOrchestrator(t *testing.T) {
	if _, err := os.Stat(dockerSock); err == nil {
		t.Fatalf("the Docker socket the suite would use exists (%s): a test without a fake would reach a real engine", dockerSock)
	}
	if dockerAvailable() {
		t.Fatal("dockerAvailable says yes with no fake in place")
	}
	if k8sAvailable() {
		t.Fatal("k8sAvailable says yes with no fake in place")
	}
}
