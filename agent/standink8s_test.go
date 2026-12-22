package agent

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	sessA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sessB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tokA  = "cccccccccccccccccccccccccccccccc"
)

// standinCluster is the fake API server with what a Deployment controller and
// a kubelet do to one Deployment: a pod per replica from the template as it
// is, replaced when it changes. rollouts counts the replacements.
type standinCluster struct {
	*fakeAPIServer
	rollouts int
	last     map[string]any
}

func newStandinCluster(t *testing.T, deployment string) *standinCluster {
	t.Helper()
	sc := &standinCluster{fakeAPIServer: newFakeAPIServer(t, testNS, testPodIP)}
	t.Setenv(mountImageEnv, "plug:test")
	old := standinPoll
	standinPoll = 5 * time.Millisecond
	t.Cleanup(func() { standinPoll = old })
	d := decodeObj(t, deployment)
	sc.add("deployments", d)
	sc.add("services", k8sObject("Service", "orders", nil, nil, map[string]any{
		"selector": map[string]any{"app": "orders"},
		"ports":    []any{map[string]any{"name": "http", "port": 80, "targetPort": "http"}},
	}))
	sc.reconcile()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				sc.reconcile()
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return sc
}

func (sc *standinCluster) reconcile() {
	d := sc.get("deployments", "orders")
	tpl := asMap(asMap(d["spec"])["template"])
	if reflect.DeepEqual(tpl, sc.last) {
		return
	}
	sc.mu.Lock()
	sc.last = tpl
	sc.rollouts++
	n := sc.rollouts
	sc.objects["pods"] = nil
	sc.mu.Unlock()
	tpl = deepCopyJSON(tpl).(map[string]any)
	meta := child(tpl, "metadata")
	meta["name"] = fmt.Sprintf("orders-h%d-x", n)
	child(meta, "labels")["pod-template-hash"] = fmt.Sprintf("h%d", n)
	meta["ownerReferences"] = []any{map[string]any{"kind": "ReplicaSet", "name": fmt.Sprintf("orders-h%d", n), "controller": true}}
	var st []any
	for _, c := range asSlice(asMap(tpl["spec"])["containers"]) {
		st = append(st, map[string]any{"name": asMap(c)["name"], "state": map[string]any{"running": map[string]any{"startedAt": "now"}}})
	}
	tpl["status"] = map[string]any{"phase": "Running", "podIP": fmt.Sprintf("10.9.0.%d", n), "containerStatuses": st}
	sc.add("pods", tpl)
}

func (sc *standinCluster) spec() map[string]any {
	return asMap(sc.get("deployments", "orders")["spec"])
}

const standinDep = `{"metadata":{"name":"orders","resourceVersion":"7"},"spec":{"replicas":1,"template":{"metadata":{"labels":{"app":"orders"}},"spec":{
"containers":[{"name":"orders","image":"orders:1","command":["/app"],"ports":[{"name":"http","containerPort":8080}],
"readinessProbe":{"httpGet":{"path":"/r","port":"http"}},
"volumeMounts":[{"name":"data","mountPath":"/data"},{"name":"tls","mountPath":"/etc/tls"}]}],
"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"orders"}},{"name":"tls","secret":{"secretName":"tls"}}]}}}}`

func standinPairs(port string) []portPair { return []portPair{{cluster: "80", agent: port}} }

func TestK8sStandinTakesThePlaceAndGivesItBack(t *testing.T) {
	sc := newStandinCluster(t, standinDep)
	liveSessions(t, testPodIP+":41017")
	before, svcBefore := sc.spec(), sc.get("services", "orders")

	said := verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("41017"), sessA, tokA, nil) })
	for _, want := range []string{"stand-in workload=deployment/orders", " host=10.9.0.2", " relay=8080=" + testPodIP + ":41017", " file=/etc/tls", " volume=/data"} {
		if !strings.Contains(said, want) {
			t.Errorf("answer %q lacks %q", said, want)
		}
	}
	if !reflect.DeepEqual(sc.get("services", "orders"), svcBefore) {
		t.Error("the Service must not be touched: a GitOps controller owns it")
	}
	c := containerNamed(asMap(asMap(sc.spec()["template"])["spec"]), "orders")
	if !isStandinCommand(asSlice(c["command"])) {
		t.Fatalf("command %v", c["command"])
	}

	// The agent restarted: new port, same session. Nothing restarts.
	liveSessions(t, testPodIP+":52000")
	said = verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("52000"), sessA, tokA, nil) })
	if !strings.Contains(said, " relay=8080="+testPodIP+":52000") {
		t.Errorf("answer %q", said)
	}
	if sc.rollouts != 2 {
		t.Errorf("%d rollouts, want 2: a reconnection must not restart the pod", sc.rollouts)
	}

	// Another session is refused while this one lives.
	said = verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("6000"), sessB, tokA, nil) })
	if !strings.Contains(said, "another live session") {
		t.Errorf("answer %q", said)
	}

	if said = verbReply(t, func() { k8sUnserve("orders") }); said != "ok" {
		t.Fatalf("unserve answered %q", said)
	}
	if got := sc.spec(); !reflect.DeepEqual(got, before) {
		t.Errorf("not as it was:\n%v\nwant\n%v", got, before)
	}
}

// A killed session: the workload comes back by the sweep, not at the first
// silence, which an agent restart causes too, and not later than the next pass.
func TestK8sStandinSweep(t *testing.T) {
	sc := newStandinCluster(t, standinDep)
	live := liveSessions(t, testPodIP+":41017")
	was := standinLater
	standinLater = func(time.Duration, func()) {}
	t.Cleanup(func() { standinLater = was })
	before := sc.spec()
	verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("41017"), sessA, tokA, nil) })

	now := time.Now()
	k8sSweepStandins(testNS, now)
	live[testPodIP+":41017"] = false
	k8sSweepStandins(testNS, now)
	if reflect.DeepEqual(sc.spec(), before) {
		t.Fatal("restored at the first silence")
	}
	// It came back in between: the clock starts again.
	live[testPodIP+":41017"] = true
	k8sSweepStandins(testNS, now)
	live[testPodIP+":41017"] = false
	k8sSweepStandins(testNS, now.Add(standinSilentGrace))
	if reflect.DeepEqual(sc.spec(), before) {
		t.Fatal("the grace must count from the last silence")
	}
	k8sSweepStandins(testNS, now.Add(2*standinSilentGrace+time.Second))
	if got := sc.spec(); !reflect.DeepEqual(got, before) {
		t.Errorf("not restored: %v", got)
	}
	if ann := asMap(asMap(sc.get("deployments", "orders")["metadata"])["annotations"]); len(ann) != 0 {
		t.Errorf("left behind: %v", ann)
	}
}

// A dead session's stand-in is replaced by the next one's in ONE edit, and the
// receipt names the workload's own command, not the stand-in's.
func TestK8sStandinOverADeadOne(t *testing.T) {
	sc := newStandinCluster(t, standinDep)
	live := liveSessions(t, testPodIP+":41017", testPodIP+":41018")
	before := sc.spec()
	verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("41017"), sessA, tokA, nil) })
	live[testPodIP+":41017"] = false
	said := verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("41018"), sessB, tokA, nil) })
	if !strings.HasPrefix(said, "stand-in ") || sc.rollouts != 3 {
		t.Errorf("answer %q, %d rollouts", said, sc.rollouts)
	}
	verbReply(t, func() { k8sUnserve("orders") })
	if got := sc.spec(); !reflect.DeepEqual(got, before) {
		t.Errorf("not as it was: %v", got)
	}
}

// A GitOps controller puts the command back at once: the session is told what
// to change, nothing of plug stays behind, and plug does not insist.
func TestK8sStandinTakenBack(t *testing.T) {
	sc := newStandinCluster(t, standinDep)
	liveSessions(t, testPodIP+":41017")
	before := sc.spec()
	stop := make(chan struct{})
	done := make(chan struct{})
	n := 0
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			sc.edit("deployments", "orders", func(o map[string]any) {
				if c := containerNamed(podTemplateSpec(o), "orders"); isStandinCommand(asSlice(c["command"])) {
					c["command"] = []any{"/app"}
					n++
				}
			})
		}
	}()
	said := verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("41017"), sessA, tokA, nil) })
	close(stop)
	<-done
	if strings.HasPrefix(said, "stand-in ") {
		// The pod was seen running before the controller acted: the session
		// finds out when it asks again.
		said = verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("41017"), sessA, tokA, nil) })
		verbReply(t, func() { k8sUnserve("orders") })
	}
	if !strings.Contains(said, "put back by what manages it") || n != 1 {
		t.Errorf("answer %q after %d edits", said, n)
	}
	if got := sc.spec(); !reflect.DeepEqual(got, before) {
		t.Errorf("left behind: %v", got)
	}
}

// Two controllers write the object at once: the edit is made again on what is
// there, never over it.
func TestK8sStandinRetriesOnConflict(t *testing.T) {
	sc := newStandinCluster(t, standinDep)
	liveSessions(t, testPodIP+":41017")
	n := 0
	sc.refuseWith(func(method, path string) (int, string) {
		if method == "PATCH" && strings.Contains(path, "/deployments/") {
			if n++; n == 1 {
				return 409, "the object has been modified"
			}
		}
		return 0, ""
	})
	if said := verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("41017"), sessA, tokA, nil) }); !strings.HasPrefix(said, "stand-in ") {
		t.Errorf("answer %q", said)
	}
}

func TestK8sStandinUnsupported(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*standinCluster)
		port    string
		want    string
	}{
		"no right to edit": {func(sc *standinCluster) {
			sc.refuseWith(func(m, p string) (int, string) {
				if m == "PATCH" {
					return 403, "cannot patch resource"
				}
				return 0, ""
			})
		}, "80", "may not edit"},
		"a port the Service lacks": {func(*standinCluster) {}, "9999", "no port 9999"},
		"no selector": {func(sc *standinCluster) {
			sc.edit("services", "orders", func(o map[string]any) { delete(asMap(o["spec"]), "selector") })
		}, "80", "selects no pod"},
	} {
		t.Run(name, func(t *testing.T) {
			sc := newStandinCluster(t, standinDep)
			liveSessions(t)
			before := sc.spec()
			tc.prepare(sc)
			said := verbReply(t, func() {
				k8sStandin(testNS, "orders", []portPair{{cluster: tc.port, agent: "41017"}}, sessA, tokA, nil)
			})
			if !strings.HasPrefix(said, "error: unsupported:") || !strings.Contains(said, tc.want) {
				t.Errorf("answer %q", said)
			}
			if !reflect.DeepEqual(sc.spec(), before) {
				t.Error("the workload was changed")
			}
		})
	}
}

// A stand-in that cannot start gives the workload back at once.
func TestK8sStandinThatDoesNotStart(t *testing.T) {
	sc := newStandinCluster(t, standinDep)
	liveSessions(t, testPodIP+":41017")
	before := sc.spec()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			sc.edit("pods", "orders-h2-x", func(o map[string]any) {
				o["status"] = map[string]any{"phase": "Pending", "initContainerStatuses": []any{map[string]any{"name": standinBinary,
					"state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff", "message": "no such image"}}}}}
			})
		}
	}()
	said := verbReply(t, func() { k8sStandin(testNS, "orders", standinPairs("41017"), sessA, tokA, nil) })
	if strings.HasPrefix(said, "stand-in ") {
		t.Skip("the pod ran before the test could fail it")
	}
	if !strings.Contains(said, "no such image") {
		t.Errorf("answer %q", said)
	}
	if got := sc.spec(); !reflect.DeepEqual(got, before) {
		t.Errorf("not given back: %v", got)
	}
}

func TestPortNumber(t *testing.T) {
	cs := []any{map[string]any{"ports": []any{map[string]any{"name": "http", "containerPort": float64(8080)}}}}
	for _, tc := range []struct {
		in   any
		want string
		ok   bool
	}{{float64(80), "80", true}, {"8081", "8081", true}, {"http", "8080", true}, {"grpc", "", false}, {nil, "", false}} {
		if got, ok := portNumber(tc.in, cs); got != tc.want || ok != tc.ok {
			t.Errorf("%v: %q %v", tc.in, got, ok)
		}
	}
}
