//go:build darwin || windows

package main

import "testing"

// A cluster key is host + ":" + port and the host may be an IPv6 literal. The
// daemon took it apart with net.SplitHostPort, which wants the literal in
// brackets: the split failed and the whole key was dialled as a host with no
// port. Would have caught: SplitHostPort on a key nobody brackets.
func TestAClusterKeySplitsAtItsLastColon(t *testing.T) {
	for key, want := range map[string][2]string{
		"cluster.example:2222": {"cluster.example", "2222"},
		"192.0.2.10:32222":     {"192.0.2.10", "32222"},
		"fd00::1:2222":         {"fd00::1", "2222"},
		"::1:2222":             {"::1", "2222"},
		"nokey":                {"nokey", ""},
	} {
		host, port := splitClusterKey(key)
		if host != want[0] || port != want[1] {
			t.Errorf("%s split into %q and %q, want %q and %q", key, host, port, want[0], want[1])
		}
	}
}
