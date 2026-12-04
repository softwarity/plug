package agent

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// The kubelet's own rules for a container's environment, for the two places
// the agent has to apply them itself: the pod SPEC fallback, when the running
// process cannot be read at all, and the values a plug pod reading the
// workload's spec resolves for ITSELF (its own name, its own address), which
// must be the workload's.
//
// What the kubelet does, and so what this does, in order: the envFrom sources
// one after the other (a prefix in front of each key), then the env entries,
// which override them, each value's $(VAR) expanded against what came before
// it. A fieldRef reads the pod, a resourceFieldRef the container's resources.
// A secretKeyRef or configMapKeyRef needs the object, which this side never
// reads: the process, or the plug pod the kubelet filled, is where those come
// from.

// k8sPodObject is the raw pod, read whole: the fields the rules above read are
// spread across metadata, spec and status, and the plug pod copies whole
// blocks of the spec rather than re-typing them.
type k8sPodObject = map[string]any

// k8sRawPod reads one pod as it is.
func k8sRawPod(ns, pod string) (k8sPodObject, error) {
	var out map[string]any
	code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/"+pod, nil, &out)
	if err == nil && code != 200 {
		err = fmt.Errorf("the API answered %d", code)
	}
	return out, err
}

// podContainer is the named container of a raw pod, or the first one.
func podContainer(pod k8sPodObject, name string) map[string]any {
	cs, _ := asMap(pod["spec"])["containers"].([]any)
	for _, c := range cs {
		if m := asMap(c); name == "" || m["name"] == name {
			return m
		}
	}
	return nil
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// kubeExpand is the kubelet's $(VAR) expansion: $(NAME) is the value NAME had
// before this one, $$ is a literal $, and a reference to a name nobody defined
// is left as written, the way the kubelet leaves it.
func kubeExpand(s string, lookup func(string) (string, bool)) string {
	if !strings.Contains(s, "$") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '$':
			b.WriteByte('$')
			i++
		case '(':
			end := strings.IndexByte(s[i+2:], ')')
			if end < 0 {
				b.WriteString(s[i:])
				return b.String()
			}
			name := s[i+2 : i+2+end]
			if v, ok := lookup(name); ok {
				b.WriteString(v)
			} else {
				b.WriteString(s[i : i+3+end])
			}
			i += 2 + end
		default:
			b.WriteByte('$')
		}
	}
	return b.String()
}

// fieldRefValue is what the kubelet gives a fieldRef, read off the pod: the
// paths the downward API allows for an environment variable or a file.
func fieldRefValue(pod k8sPodObject, path string) (string, bool) {
	meta, spec, status := asMap(pod["metadata"]), asMap(pod["spec"]), asMap(pod["status"])
	switch path {
	case "metadata.name":
		return asString(meta["name"]), true
	case "metadata.namespace":
		return asString(meta["namespace"]), true
	case "metadata.uid":
		return asString(meta["uid"]), true
	case "spec.nodeName":
		return asString(spec["nodeName"]), true
	case "spec.serviceAccountName":
		return asString(spec["serviceAccountName"]), true
	case "status.podIP":
		return asString(status["podIP"]), true
	case "status.hostIP":
		return asString(status["hostIP"]), true
	case "status.podIPs", "status.hostIPs":
		key := strings.TrimPrefix(path, "status.")
		var ips []string
		for _, e := range asSlice(status[key]) {
			ips = append(ips, asString(asMap(e)["ip"]))
		}
		return strings.Join(ips, ","), true
	case "metadata.labels", "metadata.annotations":
		return downwardMap(asMap(meta[strings.TrimPrefix(path, "metadata.")])), true
	}
	for _, kind := range []string{"labels", "annotations"} {
		prefix := "metadata." + kind + "['"
		if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, "']") {
			return asString(asMap(meta[kind])[path[len(prefix):len(path)-2]]), true
		}
	}
	return "", false
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// downwardMap renders labels or annotations the way the downward API writes
// them to a file: key="value", one per line, sorted, values quoted as Go
// quotes them (the kubelet uses strconv.Quote too).
func downwardMap(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+strconv.Quote(asString(m[k])))
	}
	return strings.Join(lines, "\n")
}

// resourceFieldRefValue is what the kubelet gives a resourceFieldRef: the
// container's request or limit, divided by the divisor and rounded UP, as an
// integer. A limit the container does not set is the node's allocatable, which
// is not on the pod: false then, and the caller keeps what it had.
func resourceFieldRefValue(container map[string]any, resource, divisor string) (string, bool) {
	kind, name, ok := strings.Cut(resource, ".")
	if !ok || (kind != "limits" && kind != "requests") {
		return "", false
	}
	q := asString(asMap(asMap(container["resources"])[kind])[name])
	if q == "" {
		return "", false
	}
	v, err := parseQuantity(q)
	if err != nil {
		return "", false
	}
	d := 1.0
	if divisor != "" {
		if d, err = parseQuantity(divisor); err != nil || d <= 0 {
			return "", false
		}
	}
	return strconv.FormatInt(int64(math.Ceil(v/d-1e-9)), 10), true
}

// parseQuantity reads a Kubernetes quantity (500m, 2Gi, 1.5, 1e3, 128M) into
// its value in base units. float64 holds every value a container's resources
// take with room to spare; the kubelet's own arithmetic is exact, and the
// rounding above absorbs the difference.
func parseQuantity(s string) (float64, error) {
	s = strings.TrimSpace(s)
	mult := 1.0
	for _, suf := range []struct {
		s string
		m float64
	}{
		{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"Pi", 1 << 50}, {"Ei", 1 << 60},
		{"n", 1e-9}, {"u", 1e-6}, {"m", 1e-3}, {"k", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"P", 1e15}, {"E", 1e18},
	} {
		if strings.HasSuffix(s, suf.s) {
			s, mult = strings.TrimSuffix(s, suf.s), suf.m
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("not a quantity: %q", s)
	}
	return v * mult, nil
}

// envSource is one env entry as the spec declares it.
type envSource struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	ValueFrom *struct {
		FieldRef *struct {
			FieldPath string `json:"fieldPath"`
		} `json:"fieldRef"`
		ResourceFieldRef *struct {
			Resource string `json:"resource"`
			Divisor  any    `json:"divisor"`
		} `json:"resourceFieldRef"`
		SecretKeyRef *struct {
			Name string `json:"name"`
			Key  string `json:"key"`
		} `json:"secretKeyRef"`
		ConfigMapKeyRef *struct {
			Name string `json:"name"`
			Key  string `json:"key"`
		} `json:"configMapKeyRef"`
	} `json:"valueFrom"`
}

// envFromSource is one envFrom entry.
type envFromSource struct {
	Prefix       string `json:"prefix"`
	ConfigMapRef *struct {
		Name string `json:"name"`
	} `json:"configMapRef"`
	SecretRef *struct {
		Name string `json:"name"`
	} `json:"secretRef"`
}

func (e envFromSource) String() string {
	switch {
	case e.ConfigMapRef != nil:
		return "ConfigMap " + e.ConfigMapRef.Name
	case e.SecretRef != nil:
		return "Secret " + e.SecretRef.Name
	}
	return "an envFrom source"
}

func containerEnv(c map[string]any) (env []envSource, from []envFromSource) {
	b, _ := json.Marshal(c["env"])
	_ = json.Unmarshal(b, &env)
	b, _ = json.Marshal(c["envFrom"])
	_ = json.Unmarshal(b, &from)
	return env, from
}

// divisorString reads a divisor the API may hand back as a string or a number.
func divisorString(v any) string {
	switch d := v.(type) {
	case string:
		return d
	case float64:
		return strconv.FormatFloat(d, 'f', -1, 64)
	}
	return ""
}

// downwardEnvValue is the value the kubelet gives a fieldRef or a
// resourceFieldRef entry, from the WORKLOAD's pod and container; false for an
// entry that is neither, or one whose value is not on the pod.
func downwardEnvValue(pod k8sPodObject, c map[string]any, e envSource) (string, bool) {
	if e.ValueFrom == nil {
		return "", false
	}
	if f := e.ValueFrom.FieldRef; f != nil {
		return fieldRefValue(pod, f.FieldPath)
	}
	if r := e.ValueFrom.ResourceFieldRef; r != nil {
		return resourceFieldRefValue(c, r.Resource, divisorString(r.Divisor))
	}
	return "", false
}

// specEnvResult is what the spec alone tells of an environment.
type specEnvResult struct {
	vars []string
	// unresolved: the entries whose value lives in a Secret or ConfigMap, handed
	// over EMPTY and named so the session can say which.
	unresolved []string
	// skippedFrom: the envFrom sources, which the spec does not expand into
	// keys at all, so nothing of them can be handed over, not even an empty
	// name. Said, never left out in silence.
	skippedFrom []string
}

// specEnv resolves the container's environment from the pod alone: literal
// values with $(VAR) expanded, fieldRef and resourceFieldRef read off the pod,
// a key reference handed over empty and named, an envFrom source named. What
// the agent can tell without reading a Secret, which it does not.
func specEnv(pod k8sPodObject, c map[string]any) specEnvResult {
	env, from := containerEnv(c)
	var r specEnvResult
	for _, f := range from {
		r.skippedFrom = append(r.skippedFrom, f.String())
	}
	cur := map[string]string{}
	lookup := func(k string) (string, bool) { v, ok := cur[k]; return v, ok }
	for _, e := range env {
		v := ""
		switch {
		case e.ValueFrom == nil:
			v = kubeExpand(e.Value, lookup)
		default:
			if dv, ok := downwardEnvValue(pod, c, e); ok {
				v = dv
			} else {
				r.unresolved = append(r.unresolved, e.Name)
			}
		}
		cur[e.Name] = v
		r.vars = append(r.vars, e.Name+"="+v)
	}
	return r
}

// workloadEnvOverrides puts the WORKLOAD's values back where a plug pod that
// copied its spec resolved its own: the fieldRef and resourceFieldRef entries
// (its name, its address, its resources), and the literal values whose $(VAR)
// named one of them (k8s.pod.name=$(POD_NAME)), expanded again in the spec's
// order. Everything else the kubelet resolved for the plug pod is the
// workload's already: the same Secrets, ConfigMaps and envFrom.
func workloadEnvOverrides(pod k8sPodObject, c map[string]any, environ []string) []string {
	env, _ := containerEnv(c)
	cur := map[string]string{}
	var order []string
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, seen := cur[k]; !seen {
			order = append(order, k)
		}
		cur[k] = v
	}
	lookup := func(k string) (string, bool) { v, ok := cur[k]; return v, ok }
	for _, e := range env {
		switch {
		case e.ValueFrom != nil:
			if v, ok := downwardEnvValue(pod, c, e); ok {
				cur[e.Name] = v
			}
		case strings.Contains(e.Value, "$("):
			cur[e.Name] = kubeExpand(e.Value, lookup)
		}
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+cur[k])
	}
	return out
}
