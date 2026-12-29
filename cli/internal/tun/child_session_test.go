package tun

import (
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"testing"
)

func hasSignal(list []os.Signal, want os.Signal) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// A closed terminal sends SIGHUP, whose default action ends the process on the
// spot: the session's teardown never ran. plug outlives it like it outlives
// Ctrl-C. Would have caught: signal.Notify(sigs, SIGINT, SIGTERM) alone.
func TestAClosedTerminalDoesNotSkipTheTeardown(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("this run was itself started with SIGHUP ignored (nohup), the case of the next test")
	}
	got := SessionSignals()
	for _, want := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		if !hasSignal(got, want) {
			t.Errorf("%v is not among the signals a session outlives: %v", want, got)
		}
	}
}

// Under nohup the process was started with SIGHUP ignored, to outlive its
// terminal. Catching the signal would end that, and would hand the command the
// default action in place of the ignore it inherits. Would have caught: adding
// SIGHUP to the list without asking whether it was ignored.
func TestUnderNohupSIGHUPStaysIgnored(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGHUP to ignore there")
	}
	signal.Ignore(syscall.SIGHUP)
	t.Cleanup(func() { signal.Reset(syscall.SIGHUP) })
	if hasSignal(SessionSignals(), syscall.SIGHUP) {
		t.Fatal("SIGHUP was ignored at start and plug is about to catch it: nohup would no longer hold")
	}
}

// The command never inherits the switch that makes plug run as a core: a plug
// typed inside a session is a launcher like any other. The rest of the
// environment reaches it untouched, the launcher-to-core variables included,
// which a launcher does not read.
func TestTheCommandIsNeverToldItIsACore(t *testing.T) {
	in := []string{"PATH=/usr/bin", "PLUG_CORE=1", "PLUG_CORE_HOST=cluster.example", "APP=1", "PLUG_CORE=10"}
	got := CommandEnviron(in)
	want := []string{"PATH=/usr/bin", "PLUG_CORE_HOST=cluster.example", "APP=1", "PLUG_CORE=10"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if len(in) != 5 || in[1] != "PLUG_CORE=1" {
		t.Fatal("the caller's slice was changed")
	}

	t.Setenv("PLUG_CORE", "1")
	for _, kv := range CommandEnviron(nil) {
		if kv == "PLUG_CORE=1" {
			t.Fatal("this process's own switch reached the command")
		}
	}
}

// A hangup sent to plug alone must still end the session: it used to end plug
// on the spot, so somebody stopping it that way expects it to stop. It is
// passed on to the command like a SIGTERM, and Ctrl-C is not, since the
// terminal already gave it to the command. Would have caught: SIGHUP caught
// and kept, with the command left running and plug waiting on it for ever.
func TestAHangupIsPassedOnLikeARequestToStop(t *testing.T) {
	for sig, want := range map[os.Signal]bool{syscall.SIGTERM: true, syscall.SIGHUP: true, os.Interrupt: false} {
		if got := Relayed(sig); got != want {
			t.Errorf("Relayed(%v) = %v, want %v", sig, got, want)
		}
	}
}
