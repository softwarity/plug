package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
)

// The STAND-IN: what a Kubernetes workload becomes while a session holds its
// place. The Deployment (or StatefulSet) stays, with its name, its labels, its
// containers and its volumes; the process of one container is replaced by the
// agent binary, which relays the workload's ports to the session, serves its
// files, and writes on its own stdout what the developer's process writes. So
// the workload stops for real (it consumes no queue beside the developer's
// process), the Service in front of it is not touched, and a log collector
// files the session's lines under the workload they stand for.
//
// The edit ADDS fields and CHANGES some, and never removes one, for the sake of
// whatever else owns the object: a GitOps controller is told to leave alone what
// the field manager "plug" writes, and a field that is gone is written by
// nobody. So a probe or hook the agent binary cannot answer as it is declared
// keeps its kind and is led to where it is answered (standinProbe), and what
// was changed is in the receipt.
//
// The receipt is written by the same patch as the edit, so neither exists
// without the other, and it outlives the agent. Restoring undoes field by field
// what is still plug's: an image released during the session stays, and a
// command somebody put back is left as they put it.

const (
	standinAnn       = "plug.standin"         // receipt, on the workload object
	standinPodAnn    = "plug.standin.session" // on the pod template: which session's stand-in a pod is
	standinBinary    = "plug-standin"         // the init container and the volume that bring the binary
	standinCtlPort   = 14450
	standinKeyEnv    = "PLUG_STANDIN_KEY"   // the SHA-256 of the session's token (standinKey)
	standinTokenEnv  = "PLUG_STANDIN_TOKEN" // the token itself, as an agent up to 3.2.1 wrote it
	standinVerb      = "stand-in"
	standinOKVerb    = "stand-in-ok" // what a probe or hook that is a command runs instead
	standinEnvPrefix = "PLUG_STANDIN_"
)

// standinReceipt is how the workload is put back.
type standinReceipt struct {
	Owner     string   `json:"owner"`
	Session   string   `json:"session"`
	Names     []string `json:"names"`
	Container string   `json:"container"`
	// Command is the command the workload declared, nil when it declared none.
	Command []any `json:"command,omitempty"`
	// Changed is every other value changed in the container.
	Changed []standinChange `json:"changed,omitempty"`
	// Handlers and PostStart are what a 3.0.0 agent took out of the container:
	// read, so a session it left is put back, and no longer written.
	Handlers  map[string]map[string]any `json:"handlers,omitempty"`
	PostStart map[string]any            `json:"postStart,omitempty"`
}

// standinChange is one value of the container: where, what it was (nil when it
// was not there) and what plug made it.
type standinChange struct {
	Path []string `json:"path"`
	Was  any      `json:"was,omitempty"`
	Now  any      `json:"now"`
}

// at is the object that holds the changed value, nil when it is not there.
//
// A change with no path is not one plug wrote, and it is read from a receipt
// kept on the workload, where anything can have rewritten it: it names nothing
// (nil), which every reader takes as "not there". Slicing it anyway was a panic
// in the sweep, and the sweep is what puts every workload back.
func (s standinChange) at(c map[string]any) map[string]any {
	if len(s.Path) == 0 {
		return nil
	}
	for _, k := range s.Path[:len(s.Path)-1] {
		c = asMap(c[k])
	}
	return c
}

func (s standinChange) key() string {
	if len(s.Path) == 0 {
		return ""
	}
	return s.Path[len(s.Path)-1]
}

// holds reports whether the value is still the one plug wrote.
func (s standinChange) holds(c map[string]any) bool {
	in := s.at(c)
	return in != nil && sameJSON(in[s.key()], s.Now)
}

func sameJSON(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && string(x) == string(y)
}

// change sets a value of the container and records it, unless it is that
// already.
func (r *standinReceipt) change(c map[string]any, now any, path ...string) {
	s := standinChange{Path: path, Now: now}
	if s.holds(c) {
		return
	}
	in := s.at(c)
	s.Was = in[s.key()]
	in[s.key()] = now
	r.Changed = append(r.Changed, s)
}

var probeFields = []string{"startupProbe", "readinessProbe", "livenessProbe"}

// standinAnswers reports whether the stand-in answers a probe as it is
// declared: a connection to a port it listens on, or plain HTTP, where the
// kubelet names itself in the request. TLS hides that name, a gRPC check
// expects a service, and a command would run in the workload's image against a
// process that is not there.
func standinAnswers(probe map[string]any) bool {
	if h := asMap(probe["httpGet"]); h != nil {
		return !strings.EqualFold(asString(h["scheme"]), "HTTPS")
	}
	return asMap(probe["tcpSocket"]) != nil
}

// toStandin leads a handler to what answers it for the stand-in: its control
// port, over plain HTTP or gRPC, or its binary where a command would run. One
// that asks another host is not about this container and stays.
func (r *standinReceipt) toStandin(c map[string]any, path ...string) {
	h := standinChange{Path: append(slices.Clone(path), "")}.at(c)
	set := func(now any, keys ...string) { r.change(c, now, append(slices.Clone(path), keys...)...) }
	switch {
	case asMap(h["exec"]) != nil:
		set([]any{helperBinary, standinOKVerb}, "exec", "command")
	case asMap(h["httpGet"]) != nil && asString(asMap(h["httpGet"])["host"]) == "":
		set(int64(standinCtlPort), "httpGet", "port")
		set("HTTP", "httpGet", "scheme")
	case asMap(h["grpc"]) != nil:
		set(int64(standinCtlPort), "grpc", "port")
	}
}

// standinProbe makes a probe the stand-in's. The kubelet asks it every second
// and from the start: the deployed pod goes once the stand-in is ready, and
// the timings of the workload are those of an application that takes its time.
// How long it may fail in all is kept, and a liveness probe's timings are,
// which nothing waits for.
func (r *standinReceipt) standinProbe(c map[string]any, f string) {
	probe := asMap(c[f])
	if probe == nil {
		return
	}
	if !standinAnswers(probe) {
		r.toStandin(c, f)
	}
	if f == "livenessProbe" {
		return
	}
	or := func(key string, def int64) int64 {
		if n, ok := asInt64(probe[key]); ok && n > 0 {
			return n
		}
		return def
	}
	delay, period, failures := or("initialDelaySeconds", 0), or("periodSeconds", 10), or("failureThreshold", 3)
	if delay > 1 {
		// Not 0, which the API server keeps as no field at all.
		r.change(c, int64(1), f, "initialDelaySeconds")
	}
	if period > 1 {
		r.change(c, int64(1), f, "periodSeconds")
	}
	if n := delay + period*failures; n != failures {
		r.change(c, n, f, "failureThreshold")
	}
}

func isStandinHandler(probe map[string]any) bool {
	n, ok := asInt64(asMap(probe["tcpSocket"])["port"])
	return ok && n == standinCtlPort
}

// deepCopyJSON copies a decoded object, so an edit never reaches the original.
func deepCopyJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, y := range x {
			out[k] = deepCopyJSON(y)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, y := range x {
			out[i] = deepCopyJSON(y)
		}
		return out
	}
	return v
}

// child is m[key] as an object, created when absent.
func child(m map[string]any, key string) map[string]any {
	c := asMap(m[key])
	if c == nil {
		c = map[string]any{}
		m[key] = c
	}
	return c
}

func podTemplateSpec(obj map[string]any) map[string]any {
	return child(child(child(obj, "spec"), "template"), "spec")
}

func containerNamed(spec map[string]any, name string) map[string]any {
	for _, c := range asSlice(spec["containers"]) {
		if m := asMap(c); asString(m["name"]) == name {
			return m
		}
	}
	return nil
}

func isStandinCommand(cmd []any) bool {
	return len(cmd) > 0 && asString(cmd[0]) == helperBinary
}

// standinReceiptOf reads the receipt an object carries; ok is false when it
// carries none.
func standinReceiptOf(obj map[string]any) (r standinReceipt, ok bool, err error) {
	raw := asString(asMap(asMap(obj["metadata"])["annotations"])[standinAnn])
	if raw == "" {
		return r, false, nil
	}
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return r, true, fmt.Errorf("unreadable receipt: %v", err)
	}
	return r, true, nil
}

func setStandinReceipt(obj map[string]any, r standinReceipt) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	child(child(obj, "metadata"), "annotations")[standinAnn] = string(b)
	return nil
}

// standinKey is what a stand-in is given to know its session by: the SHA-256 of
// the session's token, never the token. A pod template, a service's spec and a
// container's environment are read by every account that may look at the
// workload, and the token is what moves the workload's ports and serves its
// files to whoever says it. So what is written there opens nothing: the session
// proves itself with the token, which only it and the agent hold, and the
// stand-in compares what it is told with what it was given. No token is no key,
// and a stand-in with no key belongs to nobody.
func standinKey(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// standinKeyGiven is the key a stand-in was started with. A workload that an
// agent up to 3.2.1 gave a stand-in carries the token itself, and a session
// that outlives the agent's update still finds its pod, restarted or not.
func standinKeyGiven(getenv func(string) string) string {
	if key := getenv(standinKeyEnv); key != "" {
		return key
	}
	return standinKey(getenv(standinTokenEnv))
}

// standinPlan is what the stand-in is given beside the workload's own spec.
type standinPlan struct {
	owner, session, name, container string
	token                           string
	init                            map[string]any // brings the binary (workloadSpec.initContainer)
	mounts                          []any          // the share: the workload's volumes again, under liveRoot
	env                             []string       // KEY=VALUE, every key under standinEnvPrefix
}

// withStandin is obj with the stand-in in place of its container's process.
// obj is not modified.
func withStandin(obj map[string]any, p standinPlan) (map[string]any, error) {
	out := deepCopyJSON(obj).(map[string]any)
	if _, held, _ := standinReceiptOf(out); held {
		return nil, fmt.Errorf("a stand-in is already in place")
	}
	spec := podTemplateSpec(out)
	c := containerNamed(spec, p.container)
	if c == nil {
		return nil, fmt.Errorf("no container %q", p.container)
	}
	for _, m := range asSlice(c["volumeMounts"]) {
		if mp := path.Clean(asString(asMap(m)["mountPath"])); mp == plugBinDir || strings.HasPrefix(mp, plugBinDir+"/") {
			return nil, fmt.Errorf("the workload mounts %s, which plug needs", mp)
		}
	}
	r := standinReceipt{Owner: p.owner, Session: p.session, Names: []string{p.name}, Container: p.container, Command: asSlice(c["command"])}

	// The command ends the agent's own arguments itself: the workload's args
	// stay in place after it, and mean nothing to the stand-in.
	c["command"] = []any{helperBinary, standinVerb, "--"}
	for _, f := range probeFields {
		r.standinProbe(c, f)
	}
	// Run in the workload's image, it would act on a process that is not there.
	if asMap(asMap(c["lifecycle"])["postStart"]) != nil {
		r.toStandin(c, "lifecycle", "postStart")
	}
	env := asSlice(c["env"])
	for _, kv := range append([]string{standinKeyEnv + "=" + standinKey(p.token)}, p.env...) {
		k, v, _ := strings.Cut(kv, "=")
		env = append(env, map[string]any{"name": k, "value": v})
	}
	c["env"] = env
	mounts := append(asSlice(c["volumeMounts"]), map[string]any{"name": standinBinary, "mountPath": plugBinDir})
	c["volumeMounts"] = append(mounts, p.mounts...)

	init := deepCopyJSON(p.init).(map[string]any)
	init["name"] = standinBinary
	init["volumeMounts"] = []any{map[string]any{"name": standinBinary, "mountPath": plugBinDir}}
	spec["initContainers"] = append(asSlice(spec["initContainers"]), init)
	spec["volumes"] = append(asSlice(spec["volumes"]), map[string]any{"name": standinBinary, "emptyDir": map[string]any{}})
	child(child(child(child(out, "spec"), "template"), "metadata"), "annotations")[standinPodAnn] = p.session
	return out, setStandinReceipt(out, r)
}

// withoutStandin is obj as it was before withStandin, everything changed since
// by anybody else kept. An object with no receipt, or no trace left of the
// stand-in (a controller put the workload back), loses what remains of it.
func withoutStandin(obj map[string]any) (map[string]any, error) {
	r, _, err := standinReceiptOf(obj)
	if err != nil {
		return nil, err
	}
	out := deepCopyJSON(obj).(map[string]any)
	spec := podTemplateSpec(out)
	if c := containerNamed(spec, r.Container); c != nil {
		if isStandinCommand(asSlice(c["command"])) {
			setOrDrop(c, "command", r.Command)
		}
		for _, s := range r.Changed {
			if !s.holds(c) {
				continue // somebody put it back, or set another
			}
			if s.Was == nil {
				delete(s.at(c), s.key())
			} else {
				s.at(c)[s.key()] = s.Was
			}
		}
		for f, h := range r.Handlers {
			probe := asMap(c[f])
			if probe == nil || !isStandinHandler(probe) {
				continue
			}
			delete(probe, "tcpSocket")
			for k, v := range h {
				probe[k] = v
			}
		}
		if r.PostStart != nil && asMap(asMap(c["lifecycle"])["postStart"]) == nil {
			child(c, "lifecycle")["postStart"] = r.PostStart
		}
		setOrDrop(c, "env", without(c["env"], func(m map[string]any) bool {
			return strings.HasPrefix(asString(m["name"]), standinEnvPrefix)
		}))
		setOrDrop(c, "volumeMounts", without(c["volumeMounts"], func(m map[string]any) bool {
			p := path.Clean(asString(m["mountPath"]))
			return p == plugBinDir || strings.HasPrefix(p, plugBinDir+"/")
		}))
	}
	named := func(m map[string]any) bool { return asString(m["name"]) == standinBinary }
	setOrDrop(spec, "initContainers", without(spec["initContainers"], named))
	setOrDrop(spec, "volumes", without(spec["volumes"], named))
	dropAnnotation(asMap(asMap(asMap(out["spec"])["template"])["metadata"]), standinPodAnn)
	dropAnnotation(asMap(out["metadata"]), standinAnn)
	return out, nil
}

func without(list any, drop func(map[string]any) bool) []any {
	var out []any
	for _, x := range asSlice(list) {
		if !drop(asMap(x)) {
			out = append(out, x)
		}
	}
	return out
}

// setOrDrop keeps an emptied list from being left behind as [], which is not
// what an object that never had one looks like.
func setOrDrop(m map[string]any, key string, list []any) {
	if len(list) == 0 {
		delete(m, key)
		return
	}
	m[key] = list
}

func dropAnnotation(meta map[string]any, key string) {
	ann := asMap(meta["annotations"])
	delete(ann, key)
	if meta != nil && len(ann) == 0 {
		delete(meta, "annotations")
	}
}

// standinPatch is the merge patch that turns before into after, bound to the
// version before was read at: an object changed in between is refused with a
// 409 and read again, never overwritten. A list goes whole, as a merge patch
// has it.
func standinPatch(before, after map[string]any) map[string]any {
	patch := mergeDiff(before, after)
	child(patch, "metadata")["resourceVersion"] = asMap(before["metadata"])["resourceVersion"]
	return patch
}

func mergeDiff(before, after map[string]any) map[string]any {
	out := map[string]any{}
	for k, b := range before {
		a, there := after[k]
		if !there {
			out[k] = nil
			continue
		}
		bm, am := asMap(b), asMap(a)
		if bm != nil && am != nil {
			if d := mergeDiff(bm, am); len(d) > 0 {
				out[k] = d
			}
		} else if !reflect.DeepEqual(a, b) {
			out[k] = a
		}
	}
	for k, a := range after {
		if _, there := before[k]; !there {
			out[k] = a
		}
	}
	return out
}
