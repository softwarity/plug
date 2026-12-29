//go:build linux

package tun

// graftDir is where the datapath publishes state readable from outside the
// process. On Linux there is no shared daemon to graft onto (each launch is
// autonomous) but `plug doctor` still wants to know which servers a running
// session forwards to, and this is where that is written. Best-effort: a
// session that cannot create it simply publishes nothing, and doctor says so.
var graftDir = "/var/run/plug" // overridable in tests

// SharedKnownHosts is Windows-only (its SYSTEM service needs a user-writable TOFU
// file). Elsewhere dialTunnel pins under the user's ~/.plug, so this returns "".
func SharedKnownHosts() string { return "" }
