//go:build linux

package tun

import (
	"os"
	"testing"
)

// The shim is named by its path unless the privilege crosses the exec by
// itself. A launcher running the session holds file capabilities, and the
// kernel grants those from the file only when it is reached through a mount of
// the current namespace: named by /proc/self/exe from inside the child's fresh
// mount namespace, the shim came up with none and every session ended on
// "cannot create a private mount namespace (operation not permitted)". A test
// process has no ambient capability, which is that launcher's case exactly.
// Would have caught: /proc/self/exe for every re-execution.
func TestTheShimIsNamedByItsPathWhenThePrivilegeComesFromTheFile(t *testing.T) {
	if ambientCap(capSysAdmin) {
		t.Skip("this process holds CAP_SYS_ADMIN in its ambient set: the downloaded core's case")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if got := shimPath(); got != self {
		t.Fatalf("the shim would be re-executed as %q, want this binary's own path %q: file capabilities "+
			"are not granted through a /proc link from another mount namespace", got, self)
	}
}
