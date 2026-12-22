package agent

import "testing"

// A stand-in on Swarm is asked for by its task, and is still a helper: the
// port the client is told becomes the one it listens on.
func TestMountDialPortOfASwarmTask(t *testing.T) {
	for host, want := range map[string]string{
		"plug-mnt-web-1": "1445", swarmTasksPfx + "plug-mnt-web-1": "1445",
		"nas": "445", swarmTasksPfx + "nas": "445",
	} {
		if got := mountDialPort(host, "445"); got != want {
			t.Errorf("%s: port %s, want %s", host, got, want)
		}
	}
}
