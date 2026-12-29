//go:build linux

package tun

import (
	"os/exec"
	"testing"
)

// The scoped half of the VPN probe runs wherever systemd-resolved is one of
// the machine's resolvers, first in its list or not. It used to ask for the
// stub FIRST: a CI runner that lists another local server before it skipped
// the half, and scripts/selftest.sh, which requires it, failed the job for the
// runner it had landed on. A machine that does not list the stub at all still
// has no scope to prove. Would have caught: original[0] != resolvedStub as the
// test for "systemd-resolved is here".
func TestTheScopedHalfRunsWhereverTheStubIsListed(t *testing.T) {
	if _, err := exec.LookPath("resolvectl"); err != nil {
		t.Skip("no resolvectl on this machine: there is no scope to declare, whatever the file lists")
	}
	for _, c := range []struct {
		name              string
		servers           []string
		scoped, stubFirst bool
	}{
		{"the stub alone", []string{resolvedStub}, true, true},
		{"the stub first", []string{resolvedStub, "192.0.2.1"}, true, true},
		{"another local server before the stub", []string{"127.0.0.100", resolvedStub, "192.0.2.1"}, true, false},
		{"the upstream servers themselves", []string{"192.0.2.1", "192.0.2.2"}, false, false},
		{"nothing", nil, false, false},
	} {
		path, scoped, stubFirst := resolvedScopes(c.servers)
		if scoped != c.scoped || stubFirst != c.stubFirst {
			t.Errorf("%s: scoped=%v stubFirst=%v, want %v and %v", c.name, scoped, stubFirst, c.scoped, c.stubFirst)
		}
		if scoped && path == "" {
			t.Errorf("%s: a scope to declare and no resolvectl to declare it with", c.name)
		}
	}
}
