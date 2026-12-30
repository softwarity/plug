package agent

import (
	"strings"
	"testing"
)

// The Swarm backend, against the fake Engine as a manager: a takeover scales
// the real service to zero behind a signpost SERVICE, the boot sweep scales it
// back, and the agent's own service is never parked. Each test names the bug
// it would have caught.

// swarmAgent is a task of the stack's plug service on the stack's overlay: the
// shape dockerSelf reports on Swarm, handed in directly.
func swarmAgent(t *testing.T, fe *fakeEngine) selfInfo {
	t.Helper()
	fe.setSwarm(true)
	fe.addNetwork("shop_net", "overlay", false)
	plug := fe.addService("shop_plug", nil, 1, map[string][]string{"shop_net": {"plug"}})
	return selfInfo{
		id: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", name: "shop_plug.1.task1",
		service: "shop_plug", serviceID: plug.ID, image: "example/plug:test",
		nets: []netRef{{name: "shop_net", overlay: true, addrs: []string{"10.0.1.5"}}},
	}
}

// A takeover of a stack service: the signpost service is created on the
// overlay with the alias, carrying the receipt (which service, how many
// replicas), BEFORE the real service is scaled to zero. Would have caught: a
// receipt recording the wrong replica count, a relay to the service VIP rather
// than the task, a scale-down with no signpost yet in DNS.
func TestSwarmServeTakeoverScalesTheServiceToZeroAndCreatesTheSignpost(t *testing.T) {
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	web := fe.addService("shop_web", nil, 2, map[string][]string{"shop_net": {"web"}})
	liveSessions(t)

	pairs := []portPair{{cluster: "80", agent: "41017"}}
	if said := verbReply(t, func() { swarmServe("web", pairs, self) }); said != "dynamic parked" {
		t.Fatalf("takeover answered %q, want \"dynamic parked\"", said)
	}

	sp, ok := fe.spec(signpostName("web"))
	if !ok {
		t.Fatal("no signpost service was created")
	}
	want := map[string]string{
		signpostLabel: "1", signpostNameLabel: "web", signpostOwnerLabel: "shop_plug",
		sessionOwnerLabel: "shop_plug.1.task1:41017", parkedServiceLabel: "shop_web", parkedReplicasLabel: "2",
	}
	for k, v := range want {
		if sp.Labels[k] != v {
			t.Errorf("signpost label %s = %q, want %q", k, sp.Labels[k], v)
		}
	}
	if got := strings.Join(sp.TaskTemplate.ContainerSpec.Command, " "); got != "/usr/local/bin/plug-agent signpost 80 shop_plug.1.task1:41017" {
		t.Errorf("signpost command = %q: it must relay to the TASK holding the session, never the service VIP", got)
	}
	if len(sp.TaskTemplate.Networks) != 1 || sp.TaskTemplate.Networks[0].Target != "shop_net" ||
		strings.Join(sp.TaskTemplate.Networks[0].Aliases, ",") != "web" {
		t.Errorf("the signpost must join the stack overlay with the name as alias, got %+v", sp.TaskTemplate.Networks)
	}
	if sp.Mode.Replicated == nil || sp.Mode.Replicated.Replicas != 1 {
		t.Errorf("one signpost task, got %+v", sp.Mode)
	}
	if ws, _ := fe.spec(web.ID); ws.Mode.Replicated == nil || ws.Mode.Replicated.Replicas != 0 {
		t.Errorf("the real service was not parked (scaled to 0), got %+v", ws.Mode)
	}
	if ps, _ := fe.spec(self.serviceID); ps.Mode.Replicated == nil || ps.Mode.Replicated.Replicas != 1 {
		t.Error("the agent's own service was touched by a takeover of another name")
	}
	log := fe.requests()
	create, scale := index(log, "POST", "/services/create"), index(log, "POST", "/services/"+web.ID+"/update")
	if create < 0 || scale < 0 || create > scale {
		t.Errorf("the signpost must exist before the workload is scaled down (create at %d, scale at %d):\n%s", create, scale, strings.Join(log, "\n"))
	}
}

// The Swarm shape of the 2026-10-02 bug: the receipt is in the signpost
// service's labels, so a sweep whose scale-back the manager refuses must keep
// the signpost, say so once, and succeed on a later pass; deleting it would
// leave a deployed service at zero replicas with nothing recording why.
func TestDockerGCKeepsTheSwarmSignpostWhenTheScaleBackFails(t *testing.T) {
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	agentIs(t, self)
	liveSessions(t)
	resetGcNotes()
	web := fe.addService("shop_web", nil, 0, map[string][]string{"shop_net": {"web"}})
	sp := fe.addService(signpostName("web"), map[string]string{
		signpostLabel: "1", signpostNameLabel: "web", signpostOwnerLabel: "shop_plug",
		sessionOwnerLabel: "shop_plug.1.task0:41017", parkedServiceLabel: "shop_web", parkedReplicasLabel: "2",
	}, 1, map[string][]string{"shop_net": {"web"}})

	fe.refuseWith(func(method, path string) (int, string) {
		if method == "POST" && path == "/services/shop_web/update" {
			return 500, "rpc error: code = Unavailable desc = raft: no leader"
		}
		return 0, ""
	})
	said := stderrOf(t, func() { dockerGC(); dockerGC() })
	if fe.service(sp.ID) == nil {
		t.Fatal("the sweep deleted the signpost service although the scale-back failed: the receipt is gone with it")
	}
	if ws, _ := fe.spec(web.ID); ws.Mode.Replicated == nil || ws.Mode.Replicated.Replicas != 0 {
		t.Errorf("the service is reported scaled although the manager refused, got %+v", ws.Mode)
	}
	if n := strings.Count(said, "could not scale"); n != 1 {
		t.Errorf("the failure must be said once per boot, not %d times:\n%s", n, said)
	}

	fe.refuseWith(nil)
	said = stderrOf(t, dockerGC)
	if ws, _ := fe.spec(web.ID); ws.Mode.Replicated == nil || ws.Mode.Replicated.Replicas != 2 {
		t.Errorf("the sweep did not scale the parked service back to its receipt's count, got %+v", ws.Mode)
	}
	if fe.service(sp.ID) != nil {
		t.Error("the signpost service outlived a successful scale-back")
	}
	if !strings.Contains(said, "after an earlier failure") {
		t.Errorf("the recovery closes the earlier note, got:\n%s", said)
	}
}

// A lingering signpost (a clean unserve, holding the VIP warm) is not an
// orphan: within its grace the sweep leaves it, whoever stamped it, and past
// the grace it goes. Would have caught: a boot sweep that read every linger as
// a leftover and killed the address the linger exists to keep.
func TestDockerGCHonoursTheSwarmLingerGrace(t *testing.T) {
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	agentIs(t, self)
	liveSessions(t)
	fresh := fe.addService(signpostName("web"), map[string]string{
		signpostLabel: "1", signpostNameLabel: "web", signpostOwnerLabel: "some-earlier-task", lingerLabel: lingerStamp(),
	}, 1, map[string][]string{"shop_net": {"web"}})
	stale := fe.addService(signpostName("api"), map[string]string{
		signpostLabel: "1", signpostNameLabel: "api", signpostOwnerLabel: "shop_plug", lingerLabel: "1",
	}, 1, map[string][]string{"shop_net": {"api"}})

	dockerGC()
	if fe.service(fresh.ID) == nil {
		t.Error("a linger within its grace was swept, and its VIP with it")
	}
	if fe.service(stale.ID) != nil {
		t.Error("a linger past its grace must be reaped")
	}
}

// A session that vanished is very often one that is coming back: its
// connection dropped and it reconnects within seconds, with its port answering
// nothing in between. The sweep that lands there, or the boot sweep of an agent
// that restarted, must leave the name its address: the signpost lingers, like
// one ended on purpose, and the session's next serve takes it over in place.
// Would have caught: a name that moved to a new VIP on a transport blip, under
// every caller that had cached the old one.
func TestASwarmNameKeepsItsServiceWhenASweepLandsWhileItsSessionReconnects(t *testing.T) {
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	agentIs(t, self)
	live := liveSessions(t, "shop_plug.1.task1:41017")

	if said := verbReply(t, func() { swarmServe("vip", []portPair{{cluster: "9099", agent: "41017"}}, self) }); said != "dynamic" {
		t.Fatalf("serving a name nobody deploys answered %q", said)
	}
	first := fe.service(signpostName("vip"))
	if first == nil {
		t.Fatal("no signpost service was created")
	}

	// The connection drops: the port answers nothing, and a sweep passes.
	delete(live, "shop_plug.1.task1:41017")
	dockerGC()
	after := fe.service(signpostName("vip"))
	if after == nil {
		t.Fatal("the sweep deleted the signpost of a session that was reconnecting: its address went with it")
	}
	if after.ID != first.ID {
		t.Fatalf("the signpost is another service (%s, was %s)", after.ID, first.ID)
	}
	sp, _ := fe.spec(first.ID)
	if sp.Labels[lingerLabel] == "" {
		t.Error("the signpost was left as a live one: nothing would ever reap it if its session never came back")
	}
	// A second pass, within the grace, leaves it there.
	dockerGC()
	if fe.service(first.ID) == nil {
		t.Fatal("a second sweep reaped a linger within its grace")
	}

	// The session is back, on another port, and serves its name again.
	live["shop_plug.1.task1:41055"] = true
	before := len(fe.requests())
	if said := verbReply(t, func() { swarmServe("vip", []portPair{{cluster: "9099", agent: "41055"}}, self) }); said != "dynamic" {
		t.Fatalf("serving the name again answered %q", said)
	}
	back := fe.service(signpostName("vip"))
	if back == nil || back.ID != first.ID {
		t.Fatalf("the name came back as another service: its address moved under its callers")
	}
	for _, r := range fe.requests()[before:] {
		if strings.HasPrefix(r, "POST /services/create") || strings.HasPrefix(r, "DELETE /services/") {
			t.Errorf("the name was taken back with %q, want an update in place", r)
		}
	}
	sp, _ = fe.spec(first.ID)
	if sp.Labels[lingerLabel] != "" {
		t.Error("the name is served again and still stamped as lingering: the sweep would reap it at the end of the grace")
	}
	if got := strings.Join(sp.TaskTemplate.ContainerSpec.Command, " "); !strings.HasSuffix(got, "shop_plug.1.task1:41055") {
		t.Errorf("the signpost relays to %q, want the session's new port", got)
	}
	if sp.Labels[sessionOwnerLabel] != "shop_plug.1.task1:41055" {
		t.Errorf("the signpost names %q as its session", sp.Labels[sessionOwnerLabel])
	}
}

// What a vanished session PARKED is put back, and its signpost goes, as it
// always did: the linger is for names nothing waits behind.
func TestASwarmNameThatParkedAWorkloadDoesNotLingerWhenItsSessionVanishes(t *testing.T) {
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	agentIs(t, self)
	liveSessions(t)
	resetGcNotes()
	web := fe.addService("shop_web", nil, 0, map[string][]string{"shop_net": {"web"}})
	sp := fe.addService(signpostName("web"), map[string]string{
		signpostLabel: "1", signpostNameLabel: "web", signpostOwnerLabel: "shop_plug",
		sessionOwnerLabel: "shop_plug.1.task0:41017", parkedServiceLabel: "shop_web", parkedReplicasLabel: "2",
	}, 1, map[string][]string{"shop_net": {"web"}})

	dockerGC()
	if ws, _ := fe.spec(web.ID); ws.Mode.Replicated == nil || ws.Mode.Replicated.Replicas != 2 {
		t.Errorf("the parked service was not scaled back, got %+v", ws.Mode)
	}
	if fe.service(sp.ID) != nil {
		t.Error("the signpost of a restored workload lingers: the name would answer from a relay to nothing beside the workload")
	}
}

// The agent's own service answers to `plug`, the alias its stack gives it.
// Scaling it to zero would stop the task holding the session AND every task
// that could ever restore it. The "takeover parked the agent itself" bug, on
// Swarm: refused before any service is created or scaled.
func TestSwarmServeRefusesToParkTheAgentsOwnService(t *testing.T) {
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	liveSessions(t)

	said := verbReply(t, func() { swarmServe("plug", []portPair{{cluster: "22", agent: "41017"}}, self) })
	if !strings.HasPrefix(said, "error:") || !strings.Contains(said, "this agent's own service") {
		t.Errorf("serving the agent's alias answered %q, want a refusal naming the agent's own service", said)
	}
	if ps, _ := fe.spec(self.serviceID); ps.Mode.Replicated == nil || ps.Mode.Replicated.Replicas != 1 {
		t.Fatalf("the takeover scaled the agent's service: %+v", ps.Mode)
	}
	if fe.service(signpostName("plug")) != nil {
		t.Error("a signpost was created before the refusal")
	}
	for _, l := range fe.requests() {
		if strings.HasPrefix(l, "POST /services/create") || strings.Contains(l, "/update") {
			t.Errorf("the refusal must come before anything is created or scaled, saw %q", l)
		}
	}
}

// The Swarm twin: a manager that does not list its services cannot say which
// one owns the name, and the serve refuses before creating or scaling anything.
func TestSwarmServeRefusesWhenTheServicesCannotBeListed(t *testing.T) {
	fe := newFakeEngine(t)
	self := swarmAgent(t, fe)
	fe.addService("shop_web", nil, 2, map[string][]string{"shop_net": {"web"}})
	liveSessions(t)
	fe.refuseWith(func(method, path string) (int, string) {
		if method == "GET" && path == "/services" {
			return 500, "the manager lost its quorum"
		}
		return 0, ""
	})

	said := verbReply(t, func() { swarmServe("web", []portPair{{cluster: "80", agent: "41017"}}, self) })
	if !strings.HasPrefix(said, "error:") || !strings.Contains(said, "will not serve the name blind") {
		t.Fatalf("serving with no service list answered %q, want the refusal", said)
	}
	for _, l := range fe.requests() {
		if strings.HasPrefix(l, "POST /services/create") || strings.Contains(l, "/update") {
			t.Errorf("the refusal must come before anything is created or scaled, saw %q", l)
		}
	}
}
