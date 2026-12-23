package agent

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// swarmStandinFixture is a service with a volume, a secret and a label, and a
// scheduler that runs whatever its spec says, at once.
func swarmStandinFixture(t *testing.T) (*fakeEngine, selfInfo, *fakeService) {
	t.Helper()
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	agentIs(t, self)
	resetGcNotes()
	wasPoll, wasLater := standinPoll, standinLater
	standinPoll, standinLater = time.Millisecond, func(time.Duration, func()) {}
	t.Cleanup(func() { standinPoll, standinLater = wasPoll, wasLater })
	web := fe.addService("shop_web", map[string]string{"team": "shop"}, 1, map[string][]string{"shop_net": {"web"}})
	fe.setServiceMounts(web.ID, dockerMount{Type: "volume", Name: "web-data", Source: "web-data", Destination: "/data"})
	fe.mu.Lock()
	defer fe.mu.Unlock()
	cs := anyMap(anyMap(web.Spec["TaskTemplate"])["ContainerSpec"])
	cs["Image"], cs["Env"] = "example/web:1", []any{"GREETING=hi"}
	cs["Secrets"] = []any{map[string]any{"SecretID": "s1", "SecretName": "tls", "File": map[string]any{"Name": "tls", "UID": "0", "GID": "0", "Mode": 292}}}
	run := func(s *fakeService) {
		fe.tasks = []map[string]any{{
			"ServiceID": s.ID, "NodeID": "node-1", "CreatedAt": "2026-01-01", "DesiredState": "running",
			"Status": map[string]any{"State": "running"}, "Spec": s.Spec["TaskTemplate"],
			"NetworksAttachments": []any{map[string]any{
				"Network": map[string]any{"Spec": map[string]any{"Name": "shop_net"}}, "Addresses": []any{"10.0.1.9/24"}}},
		}}
	}
	run(web)
	fe.onServiceUpdate = run
	return fe, self, web
}

func webPairs(agent string) []portPair { return []portPair{{cluster: "80", agent: agent}} }

func (fe *fakeEngine) rawSpec(id string) map[string]any {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	return roundTrip(fe.findService(id).Spec)
}

// The service keeps its name, its networks and its labels, runs the stand-in
// with its files and volume, and is then exactly as it was.
func TestSwarmStandinRoundTrip(t *testing.T) {
	fe, self, web := swarmStandinFixture(t)
	liveSessions(t, "shop_plug.1.task1:41017")
	before := fe.rawSpec(web.ID)
	said := verbReply(t, func() { swarmStandin("web", webPairs("41017"), sessA, tokA, nil, self) })
	for _, want := range []string{"stand-in workload=service/shop_web port=14450", " share-host=plug-mnt-", " host=10.0.1.9", " relay=80=shop_plug.1.task1:41017", " file=/run/secrets/tls", " volume=/data"} {
		if !strings.Contains(said, want) {
			t.Errorf("%q lacks %q", said, want)
		}
	}
	now := fe.rawSpec(web.ID)
	task := anyMap(now["TaskTemplate"])
	cs := anyMap(task["ContainerSpec"])
	if got := strings.Join(anyStrings(cs["Command"]), " "); got != "/usr/local/bin/plug-agent stand-in" {
		t.Errorf("command %q", got)
	}
	if anyMap(now["Labels"])["team"] != "shop" || !reflect.DeepEqual(now["Mode"], before["Mode"]) {
		t.Errorf("labels %v mode %v", now["Labels"], now["Mode"])
	}
	if al := anyStrings(anyMap(anySlice(task["Networks"])[0])["Aliases"]); len(al) != 2 || al[0] != "web" {
		t.Errorf("aliases %v", al)
	}
	if n := fe.service(signpostName("web")); n != nil {
		t.Error("a signpost as well")
	}
	// Its readers still see the workload, not what stands in for it.
	if env, _ := swarmEnvOf("web", swarmWorkloadOwner("web", self)); strings.Join(env, ",") != "GREETING=hi" {
		t.Errorf("env-of reads %v", env)
	}
	// Asked again after a reconnection: nothing restarts.
	version := fe.service(web.ID).Version
	verbReply(t, func() { swarmStandin("web", webPairs("41020"), sessA, tokA, nil, self) })
	if again := fe.rawSpec(web.ID); !reflect.DeepEqual(again["TaskTemplate"], now["TaskTemplate"]) || fe.service(web.ID).Version != version+1 {
		t.Error("a reconnection changed the task")
	}
	if at := verbReply(t, func() { swarmStandin("web", nil, sessA, tokA, nil, self) }); !strings.Contains(at, " volume=/data") || strings.Contains(at, "relay=") {
		t.Errorf("attached: %q", at)
	}
	if said := verbReply(t, func() { dockerUnserve("web") }); said != "ok" {
		t.Errorf("unserve: %q", said)
	}
	if after := fe.rawSpec(web.ID); !reflect.DeepEqual(after, before) {
		t.Errorf("not as it was:\n%v\n%v", after, before)
	}
}

func TestSwarmStandinHeldAndSwept(t *testing.T) {
	fe, self, web := swarmStandinFixture(t)
	live := liveSessions(t, "shop_plug.1.task1:41017")
	before := fe.rawSpec(web.ID)
	verbReply(t, func() { swarmStandin("web", webPairs("41017"), sessA, tokA, nil, self) })
	if said := verbReply(t, func() { swarmStandin("web", webPairs("41018"), sessB, tokA, nil, self) }); !strings.Contains(said, "another live session") {
		t.Errorf("a second session: %q", said)
	}
	// A release in the middle of the session stays.
	fe.mu.Lock()
	anyMap(anyMap(web.Spec["TaskTemplate"])["ContainerSpec"])["Image"] = "example/web:2"
	fe.mu.Unlock()
	live["shop_plug.1.task1:41017"] = false
	now := time.Now()
	// Another application's agent, which reaches no session of this one.
	for _, at := range []time.Time{now, now.Add(standinSilentGrace + time.Second)} {
		swarmSweepStandins("other_plug", at)
	}
	if r, held, _ := swarmReceiptOf(fe.rawSpec(web.ID)); !held || r.Agent != self.owner() {
		t.Fatalf("another agent put it back: held %v, by %q", held, r.Agent)
	}
	if asString(asMap(fe.rawSpec(web.ID)["Labels"])[standinSilentAnn]) != "" {
		t.Error("another agent started the clock")
	}
	swarmSweepStandins(self.owner(), now)
	if _, held, _ := swarmReceiptOf(fe.rawSpec(web.ID)); !held {
		t.Fatal("put back at the first silence")
	}
	swarmSweepStandins(self.owner(), now.Add(standinSilentGrace+time.Second))
	anyMap(anyMap(before["TaskTemplate"])["ContainerSpec"])["Image"] = "example/web:2"
	if after := fe.rawSpec(web.ID); !reflect.DeepEqual(after, before) {
		t.Errorf("not as it was:\n%v\n%v", after, before)
	}
}

func TestSwarmStandinNothingThere(t *testing.T) {
	_, self, _ := swarmStandinFixture(t)
	liveSessions(t)
	for _, name := range []string{"nobody", "plug"} {
		if said := verbReply(t, func() { swarmStandin(name, webPairs("41017"), sessA, tokA, nil, self) }); !strings.HasPrefix(said, "error: none:") {
			t.Errorf("%s: %q", name, said)
		}
	}
}

// Compose: the container is stopped, its stand-in has its volumes, its labels
// and its log configuration, and a reconnection does not bring it back.
func TestContainerStandin(t *testing.T) {
	fe := newFakeEngine(t)
	self := composeAgent(fe)
	agentIs(t, self)
	was := standinRemoveWait
	standinRemoveWait = 0
	t.Cleanup(func() { standinRemoveWait = was })
	web := fe.addContainer("shop-web-1", true, map[string]string{
		"com.docker.compose.project": "shop", "com.docker.compose.service": "web", "team": "shop",
	}, map[string][]string{"shop_default": {"web"}})
	fe.setContainerMounts(web.ID, dockerMount{Type: "volume", Name: "web-data", Source: "/var/lib/docker/volumes/web-data/_data", Destination: "/data"})
	web.LogConfig = map[string]any{"Type": "fluentd", "Config": map[string]any{"tag": "web"}}
	liveSessions(t, self.relayTarget()+":41017", self.relayTarget()+":41020")

	said := verbReply(t, func() { containerStandin("web", webPairs("41017"), sessA, tokA, nil, self) })
	if !strings.Contains(said, "stand-in workload=container/web") || !strings.Contains(said, " host="+signpostName("web")) || !strings.Contains(said, " volume=/data") {
		t.Fatalf("answer %q", said)
	}
	sp := fe.container(signpostName("web"))
	if sp == nil || !sp.Running || fe.container(web.ID).Running {
		t.Fatal("the workload must be stopped and the stand-in run")
	}
	if sp.Labels["team"] != "shop" || sp.Labels[composeServiceLabel] != "web" || sp.Labels["com.docker.compose.project"] != "" {
		t.Errorf("labels %v", sp.Labels)
	}
	if sp.LogConfig["Type"] != "fluentd" || len(sp.HostMounts) != 1 || sp.HostMounts[0]["Target"] != liveRoot+"/data" {
		t.Errorf("log %v mounts %v", sp.LogConfig, sp.HostMounts)
	}
	starts := func() int {
		n := 0
		for _, r := range fe.requests() {
			if strings.HasPrefix(r, "POST /containers/"+web.ID+"/start") {
				n++
			}
		}
		return n
	}
	verbReply(t, func() { containerStandin("web", webPairs("41020"), sessA, tokA, nil, self) })
	if starts() != 0 || fe.container(signpostName("web")).Labels[sessionOwnerLabel] != self.relayTarget()+":41020" {
		t.Errorf("a reconnection: started %d times, labels %v", starts(), fe.container(signpostName("web")).Labels)
	}
	if said := verbReply(t, func() { containerStandin("web", webPairs("41018"), sessB, tokA, nil, self) }); !strings.Contains(said, "another live session") {
		t.Errorf("a second session: %q", said)
	}
	verbReply(t, func() { dockerUnserve("web") })
	if !fe.container(web.ID).Running || fe.container(signpostName("web")) != nil {
		t.Error("not put back")
	}
}

// An agent that restarts finds its sessions silent for a moment: the workload
// comes back only when they stay so.
func TestContainerStandinSwept(t *testing.T) {
	fe := newFakeEngine(t)
	self := composeAgent(fe)
	agentIs(t, self)
	resetGcNotes()
	wasWait, wasLater, wasSilence := standinRemoveWait, standinLater, standinSilence
	standinRemoveWait, standinLater, standinSilence = 0, func(time.Duration, func()) {}, &silences{since: map[string]time.Time{}}
	t.Cleanup(func() { standinRemoveWait, standinLater, standinSilence = wasWait, wasLater, wasSilence })
	web := fe.addContainer("shop-web-1", true, nil, map[string][]string{"shop_default": {"web"}})
	liveSessions(t)
	verbReply(t, func() { containerStandin("web", webPairs("41017"), sessA, tokA, nil, self) })
	dockerGC()
	if fe.container(web.ID).Running {
		t.Fatal("put back at the first silence")
	}
	id := fe.container(signpostName("web")).ID
	standinSilence.since[id] = time.Now().Add(-standinSilentGrace)
	dockerGC()
	if !fe.container(web.ID).Running || fe.container(signpostName("web")) != nil {
		t.Error("not put back once the grace is over")
	}
}

// A stand-in that cannot be created leaves the workload running.
func TestContainerStandinThatDoesNotStart(t *testing.T) {
	fe := newFakeEngine(t)
	self := composeAgent(fe)
	agentIs(t, self)
	web := fe.addContainer("shop-web-1", true, nil, map[string][]string{"shop_default": {"web"}})
	liveSessions(t)
	fe.refuseWith(func(method, path string) (int, string) {
		if method == "POST" && strings.HasSuffix(path, "/stop") {
			return 500, "cannot stop"
		}
		return 0, ""
	})
	said := verbReply(t, func() { containerStandin("web", webPairs("41017"), sessA, tokA, nil, self) })
	if !strings.HasPrefix(said, "error:") || !fe.container(web.ID).Running || fe.container(signpostName("web")) != nil {
		t.Errorf("answer %q", said)
	}
}
