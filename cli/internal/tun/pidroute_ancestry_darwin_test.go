package tun

import (
	"os"
	"testing"
)

// The macOS primitives behind the ancestry walk, asked about this very
// process: they feed the live router. Windows has its own pair in
// pidroute_windows_test.go; Linux attributes no flow and has none.

func TestProcStartSelf(t *testing.T) {
	// The real per-OS procStart must return a positive, readable stamp for us.
	st, ok := procStart(os.Getpid())
	if !ok {
		mustWorkInCI(t, ok, "procStart")
		return
	}
	if st <= 0 {
		t.Fatalf("procStart(self) = %d, want > 0", st)
	}
}

func TestPpidOfSelf(t *testing.T) {
	// The real per-OS ppidOf must agree with the runtime for our own process.
	ppid, ok := ppidOf(os.Getpid())
	if !ok {
		mustWorkInCI(t, ok, "ppidOf")
		return
	}
	if ppid != os.Getppid() {
		t.Fatalf("ppidOf(self) = %d, want %d", ppid, os.Getppid())
	}
}
