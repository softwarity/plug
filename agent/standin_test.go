package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const standinFull = `{"metadata":{"name":"orders","resourceVersion":"7","annotations":{"team":"a"}},
"spec":{"replicas":2,"template":{"metadata":{"labels":{"app":"orders"}},"spec":{
 "initContainers":[{"name":"migrate","image":"orders:1"}],
 "containers":[
  {"name":"proxy","image":"proxy:1"},
  {"name":"orders","image":"orders:1","command":["/app","run"],"args":["--verbose"],
   "env":[{"name":"A","value":"1"}],
   "readinessProbe":{"httpGet":{"path":"/ready","port":"http"},"periodSeconds":2},
   "livenessProbe":{"exec":{"command":["/check"]},"periodSeconds":5},
   "startupProbe":{"httpGet":{"path":"/s","port":8443,"scheme":"HTTPS"},"initialDelaySeconds":5,"periodSeconds":5,"failureThreshold":12},
   "lifecycle":{"postStart":{"exec":{"command":["/warm"]}},"preStop":{"httpGet":{"path":"/bye","port":"http"}}},
   "volumeMounts":[{"name":"data","mountPath":"/data"}]}],
 "volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"orders"}}]}}}}`

const standinBare = `{"metadata":{"name":"orders","resourceVersion":"7"},
"spec":{"template":{"metadata":{"labels":{"app":"orders"}},"spec":{"containers":[{"name":"orders","image":"orders:1","args":["-v"],
"livenessProbe":{"tcpSocket":{"port":8080}}}]}}}}`

func decodeObj(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func testPlan() standinPlan {
	return standinPlan{owner: "10.0.0.1:4000", session: "s1", name: "orders", container: "orders", token: "tok",
		init:   map[string]any{"name": plugBinVolume, "image": "plug:1"},
		mounts: []any{map[string]any{"name": "data", "mountPath": liveRoot + "/data"}},
		env:    []string{"PLUG_STANDIN_PORTS=8080"}}
}

// overAPI sends an object through what the API does to it: the merge patch
// applied to what is stored, in JSON.
func overAPI(t *testing.T, before, after map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(standinPatch(before, after))
	if err != nil {
		t.Fatal(err)
	}
	return mergePatch(deepCopyJSON(before), decodeObj(t, string(b))).(map[string]any)
}

func TestStandinRoundTrip(t *testing.T) {
	for name, src := range map[string]string{"everything declared": standinFull, "nothing declared": standinBare} {
		t.Run(name, func(t *testing.T) {
			before := decodeObj(t, src)
			in, err := withStandin(before, testPlan())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, decodeObj(t, src)) {
				t.Fatal("the object given was modified")
			}
			stored := overAPI(t, before, in)
			c := containerNamed(podTemplateSpec(stored), "orders")
			if !isStandinCommand(asSlice(c["command"])) || c["args"] == nil {
				t.Fatalf("command %v, args %v", c["command"], c["args"])
			}
			back, err := withoutStandin(stored)
			if err != nil {
				t.Fatal(err)
			}
			if got := overAPI(t, stored, back); !reflect.DeepEqual(got, before) {
				g, _ := json.Marshal(got)
				t.Fatalf("not restored:\n%s", g)
			}
		})
	}
}

func TestStandinProbes(t *testing.T) {
	in, err := withStandin(decodeObj(t, standinFull), testPlan())
	if err != nil {
		t.Fatal(err)
	}
	c := containerNamed(podTemplateSpec(in), "orders")
	if asMap(asMap(c["readinessProbe"])["httpGet"]) == nil {
		t.Error("a plain HTTP probe is answered in place, it must not be changed")
	}
	for path, want := range map[string]any{
		"readinessProbe.periodSeconds":     1,
		"readinessProbe.failureThreshold":  6, // 3 times 2 seconds
		"startupProbe.httpGet.port":        standinCtlPort,
		"startupProbe.httpGet.scheme":      "HTTP",
		"startupProbe.httpGet.path":        "/s",
		"startupProbe.initialDelaySeconds": 1,
		"startupProbe.periodSeconds":       1,
		"startupProbe.failureThreshold":    65, // 5 seconds, then 12 times 5
		"livenessProbe.exec.command":       []any{helperBinary, standinOKVerb},
		"livenessProbe.periodSeconds":      5, // nothing waits for it
		"lifecycle.postStart.exec.command": []any{helperBinary, standinOKVerb},
		"lifecycle.preStop.httpGet.port":   "http",
	} {
		s := standinChange{Path: strings.Split(path, "."), Now: want}
		if !s.holds(c) {
			t.Errorf("%s: %v, want %v", path, s.at(c)[s.key()], want)
		}
	}
	if p := containerNamed(podTemplateSpec(in), "proxy"); !reflect.DeepEqual(p, map[string]any{"name": "proxy", "image": "proxy:1"}) {
		t.Errorf("the sidecar was touched: %v", p)
	}
}

// A release during the session is kept by the restore.
func TestStandinRestoreKeepsARelease(t *testing.T) {
	in, _ := withStandin(decodeObj(t, standinFull), testPlan())
	containerNamed(podTemplateSpec(in), "orders")["image"] = "orders:2"
	back, err := withoutStandin(in)
	if err != nil {
		t.Fatal(err)
	}
	want := decodeObj(t, standinFull)
	containerNamed(podTemplateSpec(want), "orders")["image"] = "orders:2"
	if !reflect.DeepEqual(back, want) {
		t.Fatalf("got %v", back)
	}
}

// A GitOps controller puts back the command its repository declares and leaves
// what was added: the restore takes that away and keeps the command as it is.
func TestStandinRestoreAfterAController(t *testing.T) {
	in, _ := withStandin(decodeObj(t, standinFull), testPlan())
	containerNamed(podTemplateSpec(in), "orders")["command"] = []any{"/app", "new"}
	back, err := withoutStandin(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := containerNamed(podTemplateSpec(back), "orders")["command"]; !reflect.DeepEqual(got, []any{"/app", "new"}) {
		t.Errorf("command %v", got)
	}
	if b, _ := json.Marshal(back); strings.Contains(string(b), "plug") {
		t.Errorf("left behind: %s", b)
	}
}

func TestStandinRefusals(t *testing.T) {
	in, _ := withStandin(decodeObj(t, standinBare), testPlan())
	if _, err := withStandin(in, testPlan()); err == nil {
		t.Error("a second stand-in would record the first one as the original")
	}
	p := testPlan()
	p.container = "absent"
	if _, err := withStandin(decodeObj(t, standinBare), p); err == nil {
		t.Error("no such container")
	}
	child(child(in, "metadata"), "annotations")[standinAnn] = "{"
	if _, err := withoutStandin(in); err == nil {
		t.Error("an unreadable receipt must be said, not guessed around")
	}
}

// A controller told to ignore what plug writes ignores the fields plug wrote:
// one plug takes away is written by nobody, and would be put back.
func TestStandinRemovesNoField(t *testing.T) {
	for _, h := range []string{
		`"httpGet":{"path":"/r","port":"https","scheme":"HTTPS","httpHeaders":[{"name":"A","value":"b"}]}`,
		`"httpGet":{"path":"/r","port":8080}`, `"exec":{"command":["/check","-a"]}`,
		`"grpc":{"port":9000,"service":"orders"}`, `"tcpSocket":{"port":8080}`,
		`"httpGet":{"path":"/r","port":443,"host":"elsewhere","scheme":"HTTPS"}`,
	} {
		probe := "{" + h + `,"initialDelaySeconds":5,"periodSeconds":10,"timeoutSeconds":3,"successThreshold":1,"failureThreshold":3}`
		before := decodeObj(t, `{"metadata":{"name":"orders"},"spec":{"template":{"metadata":{"labels":{"app":"orders"}},"spec":{"containers":[{"name":"orders","image":"o:1","command":["/app"],
"lifecycle":{"postStart":{`+h+`}},"startupProbe":`+probe+`,"readinessProbe":`+probe+`,"livenessProbe":`+probe+`}]}}}}`)
		in, err := withStandin(before, testPlan())
		if err != nil {
			t.Fatal(err)
		}
		stored := overAPI(t, before, in)
		if gone := missingFrom(before, stored, ""); gone != "" {
			t.Errorf("%s: plug took %s away", h, gone)
		}
		back, err := withoutStandin(stored)
		if err != nil {
			t.Fatal(err)
		}
		if got := overAPI(t, stored, back); !reflect.DeepEqual(got, before) {
			t.Errorf("%s: not restored: %v", h, got)
		}
	}
}

// missingFrom is the first field of a that b lacks.
func missingFrom(a, b any, at string) string {
	switch x := a.(type) {
	case map[string]any:
		for k, v := range x {
			y, ok := asMap(b)[k]
			if !ok {
				return at + "." + k
			}
			if gone := missingFrom(v, y, at+"."+k); gone != "" {
				return gone
			}
		}
	case []any:
		if strings.HasSuffix(at, ".command") {
			return "" // one value to the API server
		}
		for i, v := range x {
			if i >= len(asSlice(b)) {
				return at
			}
			if gone := missingFrom(v, asSlice(b)[i], at); gone != "" {
				return gone
			}
		}
	}
	return ""
}

// What somebody else set during the session stays, value by value.
func TestStandinRestoreKeepsAProbeSetSince(t *testing.T) {
	in, _ := withStandin(decodeObj(t, standinFull), testPlan())
	asMap(containerNamed(podTemplateSpec(in), "orders")["startupProbe"])["periodSeconds"] = 7
	back, err := withoutStandin(in)
	if err != nil {
		t.Fatal(err)
	}
	p := asMap(containerNamed(podTemplateSpec(back), "orders")["startupProbe"])
	if !sameJSON(p, decodeObj(t, `{"httpGet":{"path":"/s","port":8443,"scheme":"HTTPS"},"initialDelaySeconds":5,"periodSeconds":7,"failureThreshold":12}`)) {
		t.Errorf("probe %v", p)
	}
}

// A session a 3.0.0 agent left is put back by this one.
func TestStandinRestoresAReceiptOf300(t *testing.T) {
	obj := decodeObj(t, `{"metadata":{"name":"orders"},"spec":{"template":{"spec":{"containers":[{"name":"orders",
"command":["`+helperBinary+`","stand-in","--"],"readinessProbe":{"tcpSocket":{"port":14450},"periodSeconds":10}}]}}}}`)
	child(child(obj, "metadata"), "annotations")[standinAnn] = `{"owner":"o","session":"s","names":["orders"],"container":"orders",
"handlers":{"readinessProbe":{"httpGet":{"path":"/r","port":"https","scheme":"HTTPS"}}},"postStart":{"exec":{"command":["/warm"]}}}`
	back, err := withoutStandin(obj)
	if err != nil {
		t.Fatal(err)
	}
	want := decodeObj(t, `{"name":"orders","lifecycle":{"postStart":{"exec":{"command":["/warm"]}}},
"readinessProbe":{"httpGet":{"path":"/r","port":"https","scheme":"HTTPS"},"periodSeconds":10}}`)
	if got := containerNamed(podTemplateSpec(back), "orders"); !sameJSON(got, want) {
		t.Errorf("got %v", got)
	}
}
