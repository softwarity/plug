package agent

import "testing"

// A share on Swarm is dialled at its task's address, past the service's
// virtual one, and the client never sees that name. Would have caught:
// share-host=tasks.<name>, which Windows cannot put in a UNC path.
func TestAShareOnSwarmIsDialledAtItsTask(t *testing.T) {
	fe := newFakeEngine(t)
	fe.setSwarm(true)
	was := swarmTaskIP
	t.Cleanup(func() { swarmTaskIP = was })
	ip := "10.0.1.9"
	swarmTaskIP = func(string) string { return ip }
	if got := mountDialAddr("plug-mnt-web-1", "445"); got != "10.0.1.9:1445" {
		t.Errorf("got %s, want the task's address on the listen port", got)
	}
	if got := mountDialAddr("nas", "445"); got != "nas:445" {
		t.Errorf("no share of plug's: got %s, want it dialled as asked", got)
	}
	ip = ""
	if got := mountDialAddr("plug-mnt-web-1", "445"); got != "plug-mnt-web-1:1445" {
		t.Errorf("no task known: got %s, want the name", got)
	}
}

// The name the client is given exists as long as a task of the share does,
// whatever Docker published of the service.
func TestAShareOnSwarmResolvesByItsTask(t *testing.T) {
	fe := newFakeEngine(t)
	fe.setSwarm(true)
	was := swarmTaskIP
	t.Cleanup(func() { swarmTaskIP = was })
	swarmTaskIP = func(string) string { return "10.0.1.9" }
	if said := verbReply(t, func() { doResolve([]string{"resolve", "plug-mnt-web-1"}) }); said != "found" {
		t.Errorf("a share whose task answers: %q", said)
	}
}
