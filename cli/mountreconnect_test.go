package main

import (
	"strings"
	"testing"
	"time"
)

// A mount across a cut of the run's connection. The share's helper lives in
// the cluster for as long as the session's liveness port answers, and that
// port is a forward on the connection the run holds: when the network blinks,
// the connection comes back on its own, the port is another one, and the
// helper must be asked for again under it with the SAME credential, or the
// agent's sweep reaps it within the minute and the mount dies under the
// command. The mount itself is not redone: the OS's client reconnects.
//
// Driven over the real transport against an agent that cuts it, in the two
// ways a run holds its connection: since the mounts ride that connection
// instead of one of their own, this is the path a reconnect takes.
func TestAMountIsAskedForAgainWhenTheRunsConnectionComesBack(t *testing.T) {
	for _, shared := range []bool{false, true} {
		how := "the datapath in this process"
		if shared {
			how = "a shared datapath"
		}
		t.Run(how, func(t *testing.T) {
			sandboxHome(t)
			sandboxTemp(t)
			smb := installFakeSMB(t)
			autoMounts = map[string]struct {
				dir    string
				mounts []volumeMount
			}{}
			a := newCountingAgent(t, "3.2.0")
			mounts := geoMounts(t, "/data")
			stop := launchWith(t, a, shared, func(cfg *config) { cfg.mounts = mounts })
			stopped := false
			defer func() {
				if !stopped {
					stop()
				}
			}()

			first := a.commands("mount-volume ")
			if len(first) != 1 {
				t.Fatalf("the helper was asked for %d time(s) before the command, want once: %q", len(first), first)
			}
			before := strings.Fields(first[0])
			if len(before) != 5 || before[1] != "geo" || before[2] != "/data" {
				t.Fatalf("the helper was asked for as %q", first[0])
			}
			if len(smb.mounted) != 1 {
				t.Fatalf("%d mount(s) made, want one", len(smb.mounted))
			}
			conns, _ := a.seen()
			held := conns[sshUser]

			a.cut()

			var again []string
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if again = a.commands("mount-volume "); len(again) >= 2 {
					break
				}
			}
			if len(again) < 2 {
				t.Fatalf("the connection was cut and the helper was never asked for again: %q", again)
			}
			after := strings.Fields(again[len(again)-1])
			if len(after) != 5 || after[1] != "geo" || after[2] != "/data" {
				t.Fatalf("after the cut the helper was asked for as %q", again[len(again)-1])
			}
			if after[3] == before[3] {
				t.Errorf("asked again under the same liveness port %s: the session's port is a new one after a reconnect", after[3])
			}
			if after[4] != before[4] {
				t.Error("asked again with another credential: the mount the OS holds could not reconnect to that helper")
			}
			conns, _ = a.seen()
			if conns[sshUser] != held+1 {
				t.Errorf("%d connection(s) on the tunnel account after the cut, want %d: the run's own, come back, and nothing dialled beside it",
					conns[sshUser], held+1)
			}
			if len(smb.mounted) != 1 || len(smb.unmounted) != 0 {
				t.Errorf("the mount was redone or undone by the reconnect: %d mounted, %d unmounted", len(smb.mounted), len(smb.unmounted))
			}

			stop()
			stopped = true
			if len(smb.unmounted) != 1 || smb.unmounted[0] != smb.at[0] {
				t.Errorf("the teardown unmounted %q, want %q", smb.unmounted, smb.at)
			}
			gone := a.commands("unmount-volume ")
			if len(gone) == 0 {
				t.Fatalf("the teardown did not give the helper back")
			}
			if f := strings.Fields(gone[len(gone)-1]); len(f) != 4 || f[3] != after[3] {
				t.Errorf("the helper was given back as %q, want under the session's current port %s", gone[len(gone)-1], after[3])
			}
		})
	}
}
