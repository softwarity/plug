package agent

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// A workload whose image has no shell (distroless): its environment and its
// mounted files are read in a PLUG POD, its clone (its image, its spec, its
// user), and, when even that cannot be had, the spec is resolved the way the
// kubelet would, with what it cannot know named. The fixture is the case that
// asked for it: an envFrom ConfigMap, Secret key references, fieldRefs, a
// $(VAR) built on one of them, two Secret volumes and a projected token, in a
// pod that must not run as root and pulls with a secret.

func distrolessPodSpec() map[string]any {
	return map[string]any{
		"nodeName":           "node-a",
		"serviceAccountName": "orders",
		"securityContext":    map[string]any{"runAsNonRoot": true, "fsGroup": 2000},
		"imagePullSecrets":   []any{map[string]any{"name": "regcred"}},
		"volumes": []map[string]any{
			{"name": "tls", "secret": map[string]any{"secretName": "orders-tls"}},
			{"name": "amqp-ca", "secret": map[string]any{"secretName": "rabbitmq-ca-certs"}},
			{"name": "info", "downwardAPI": map[string]any{"items": []any{
				map[string]any{"path": "name", "fieldRef": map[string]any{"fieldPath": "metadata.name"}},
			}}},
			{"name": "scratch", "emptyDir": map[string]any{}},
			{"name": "kube-api-access-x", "projected": map[string]any{"sources": []any{}}},
		},
		"containers": []map[string]any{{
			"name":            "server",
			"image":           "example/orders:1",
			"imagePullPolicy": "IfNotPresent",
			"resources": map[string]any{
				"limits":   map[string]any{"memory": "256Mi", "cpu": "500m"},
				"requests": map[string]any{"cpu": "250m"},
			},
			"envFrom": []any{map[string]any{"configMapRef": map[string]any{"name": "orders-env"}}},
			"env": []any{
				map[string]any{"name": "POSTGRES_PASSWORD", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "pg", "key": "password"}}},
				map[string]any{"name": "POD_NAME", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.name"}}},
				map[string]any{"name": "POD_NAMESPACE", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.namespace"}}},
				map[string]any{"name": "MEM_MB", "valueFrom": map[string]any{"resourceFieldRef": map[string]any{"resource": "limits.memory", "divisor": "1Mi"}}},
				map[string]any{"name": "OTEL_RESOURCE_ATTRIBUTES", "value": "k8s.pod.name=$(POD_NAME),cost=$$5"},
				map[string]any{"name": "AMQP_CA_FILE", "value": "/etc/amqp-ca/ca.crt"},
			},
			"volumeMounts": []map[string]any{
				{"name": "tls", "mountPath": "/etc/tls", "readOnly": true},
				{"name": "amqp-ca", "mountPath": "/etc/amqp-ca", "readOnly": true},
				{"name": "info", "mountPath": "/etc/info"},
				{"name": "scratch", "mountPath": "/tmp"},
				{"name": "kube-api-access-x", "mountPath": "/var/run/secrets/kubernetes.io/serviceaccount"},
			},
		}},
	}
}

// seedDistroless is that workload behind a Service, Running, with an image in
// which `cat` and `ls` are not found, and the agent's own Deployment.
func seedDistroless(t *testing.T) *fakeAPIServer {
	t.Helper()
	envNotes = nil
	t.Cleanup(func() { envNotes = nil })
	fa := newFakeAPIServer(t, testNS, testPodIP)
	fa.add("services", k8sObject("Service", "orders", nil, nil, map[string]any{"selector": map[string]string{"app": "orders"}}))
	pod := k8sObject("Pod", "orders-7d9", map[string]string{"app": "orders"}, map[string]string{"team": "ops"}, distrolessPodSpec())
	fa.add("pods", pod)
	fa.edit("pods", "orders-7d9", func(o map[string]any) {
		o["status"] = map[string]any{"phase": "Running", "podIP": "10.244.0.9", "containerStatuses": []any{
			map[string]any{"name": "server", "imageID": "docker.io/example/orders@" + testDigest},
		}}
	})
	fa.add("deployments", map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "plug", "labels": map[string]string{"app": "plug"}},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []map[string]any{{"name": "plug", "image": "example/plug:test"}},
		}}},
	})
	notFound := func(cmd string) {
		fa.execFails(cmd, "", `exec: "`+strings.Fields(cmd)[0]+`": executable file not found in $PATH`)
	}
	notFound("cat /proc/1/environ")
	notFound("ls -1ApL /etc/tls")
	notFound("ls -1ApL /etc/amqp-ca")
	notFound("ls -1ApL /etc/info")
	return fa
}

// What the kubelet and the runtime resolved into the plug pod: the
// workload's Secrets and ConfigMap, the ENV its image declares, and, for the
// fieldRefs, the PLUG POD's own name.
const readerEnviron = "ORDERS_MODE=from-the-image\x00POSTGRES_PASSWORD=s3cret\x00APP_JWKS_URL=https://idp/.well-known\x00" +
	"POD_NAME=plug-read-orders\x00POD_NAMESPACE=shop\x00MEM_MB=131072\x00" +
	"OTEL_RESOURCE_ATTRIBUTES=k8s.pod.name=plug-read-orders,cost=$5\x00AMQP_CA_FILE=/etc/amqp-ca/ca.crt\x00" +
	"HOSTNAME=plug-read-orders\x00PATH=/usr/local/bin\x00"

func envMap(lines []string) map[string]string {
	m := map[string]string{}
	for _, kv := range lines {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

// The environment comes from the plug pod, with the workload's own name put
// back, and its $(POD_NAME) expanded again; the plug pod is the workload's
// clone (its image pinned to what its pod runs, the agent binary brought in,
// its node, its user), carries the spec it was made from, and nothing it
// should not.
func TestK8sEnvOfDistrolessReadsThroughAPlugPod(t *testing.T) {
	fa := seedDistroless(t)
	fa.execAnswers(helperBinary+" cat /proc/self/environ", readerEnviron)

	got := envMap(envLines(k8sEnvOf(testNS, "orders")))
	want := map[string]string{
		"ORDERS_MODE":              "from-the-image", // the image's own ENV
		"POSTGRES_PASSWORD":        "s3cret",
		"APP_JWKS_URL":             "https://idp/.well-known", // from envFrom: there at last
		"POD_NAME":                 "orders-7d9",
		"POD_NAMESPACE":            "shop",
		"MEM_MB":                   "256",
		"OTEL_RESOURCE_ATTRIBUTES": "k8s.pod.name=orders-7d9,cost=$5",
		"AMQP_CA_FILE":             "/etc/amqp-ca/ca.crt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env:\n got %v\nwant %v", got, want)
	}
	if len(envNotes) != 1 || !strings.Contains(envNotes[0], "plug pod plug-read-orders") || !strings.Contains(envNotes[0], "the same image") {
		t.Fatalf("notes = %q", envNotes)
	}

	reader := fa.get("pods", readerPodName("orders"))
	if reader == nil {
		t.Fatal("no reader pod was started")
	}
	spec := anyMap(reader["spec"])
	c := anyMap(anySlice(spec["containers"])[0])
	if img := c["image"]; img != "example/orders@"+testDigest || c["imagePullPolicy"] != "IfNotPresent" {
		t.Errorf("image = %v (%v), want the workload's, pinned to what its pod runs", img, c["imagePullPolicy"])
	}
	if cmd := anyStrings(c["command"]); !reflect.DeepEqual(cmd, []string{"/.plug/plug-agent", "hold"}) {
		t.Errorf("command = %v", cmd)
	}
	ic := anySlice(spec["initContainers"])
	if len(ic) != 2 || anyMap(ic[0])["image"] != "example/plug:test" || anyMap(ic[1])["image"] != c["image"] ||
		!reflect.DeepEqual(anyStrings(anyMap(ic[0])["command"]), []string{agentBinary, "copy-self", helperBinary}) {
		t.Errorf("init container %v: the agent's image, copying itself into /.plug", ic)
	}
	if isc := anyMap(anyMap(ic[0])["securityContext"]); isc["runAsNonRoot"] != true || isc["runAsUser"] != float64(initNonRootUID) {
		t.Errorf("init container securityContext %v: non-root, as a restricted admission asks", isc)
	}
	if !reflect.DeepEqual(anyMap(spec["securityContext"]), map[string]any{"runAsNonRoot": true, "fsGroup": float64(2000)}) {
		t.Errorf("pod securityContext %v: the workload's", spec["securityContext"])
	}
	if spec["nodeName"] != "node-a" || len(anySlice(spec["imagePullSecrets"])) != 1 || spec["restartPolicy"] != "Never" {
		t.Errorf("node %v, pull secrets %v, restart %v", spec["nodeName"], spec["imagePullSecrets"], spec["restartPolicy"])
	}
	if spec["serviceAccountName"] != "orders" || spec["automountServiceAccountToken"] != false {
		t.Errorf("account: %v, automount %v", spec["serviceAccountName"], spec["automountServiceAccountToken"])
	}
	if len(anySlice(c["envFrom"])) != 1 || len(anySlice(c["env"])) != 6 {
		t.Errorf("env %d entries, envFrom %d: the container's, as declared", len(anySlice(c["env"])), len(anySlice(c["envFrom"])))
	}
	var vols, mounts []string
	for _, v := range anySlice(spec["volumes"]) {
		vols = append(vols, anyMap(v)["name"].(string))
	}
	for _, m := range anySlice(c["volumeMounts"]) {
		mounts = append(mounts, anyMap(m)["mountPath"].(string))
	}
	if !reflect.DeepEqual(vols, []string{plugBinVolume, "tls", "amqp-ca", "info"}) || !reflect.DeepEqual(mounts, []string{plugBinDir, "/etc/tls", "/etc/amqp-ca", "/etc/info"}) {
		t.Errorf("volumes %v mounted at %v: the binary's, then the API-backed ones, never the token nor an emptyDir of the workload", vols, mounts)
	}
	meta := anyMap(reader["metadata"])
	if anyMap(meta["labels"])[readerOfLabel] != "orders" || anyMap(meta["annotations"])[readerExpiresAnn] == nil {
		t.Errorf("labels %v annotations %v", meta["labels"], meta["annotations"])
	}
	// The downwardAPI file would describe the plug pod: its item points at an
	// annotation of the plug pod that carries the WORKLOAD's name instead.
	for _, v := range anySlice(spec["volumes"]) {
		if anyMap(v)["name"] != "info" {
			continue
		}
		item := anyMap(anySlice(anyMap(anyMap(v)["downwardAPI"])["items"])[0])
		ref := anyMap(item["fieldRef"])["fieldPath"]
		if ref != "metadata.annotations['"+downwardAnnPrefix+"0']" || item["path"] != "name" ||
			anyMap(meta["annotations"])[downwardAnnPrefix+"0"] != "orders-7d9" {
			t.Errorf("downward item %v, annotations %v", item, meta["annotations"])
		}
	}

	// The files-of that follows finds the same pod: no second one is started.
	before := countRequests(fa, "POST /api/v1/namespaces/"+testNS+"/pods")
	fa.execAnswers(helperBinary+" ls -1ApL /etc/tls", "..data/\nca.crt\ntls.crt\ntls.key\n")
	fa.execAnswers(helperBinary+" ls -1ApL /etc/amqp-ca", "ca.crt\n")
	fa.execAnswers(helperBinary+" ls -1ApL /etc/info", "name\n")
	for _, f := range []string{"/etc/tls/ca.crt", "/etc/tls/tls.crt", "/etc/tls/tls.key", "/etc/amqp-ca/ca.crt"} {
		fa.execAnswers(helperBinary+" cat "+f, "PEM of "+f)
	}
	// What the kubelet writes from that annotation.
	fa.execAnswers(helperBinary+" cat /etc/info/name", "orders-7d9")
	paths, tb, notes := k8sFilesOf(testNS, "orders")
	if len(notes) != 0 || !reflect.DeepEqual(paths, []string{"/etc/tls", "/etc/amqp-ca", "/etc/info"}) {
		t.Fatalf("paths %v notes %q", paths, notes)
	}
	files := tarFiles(t, tb)
	for _, f := range []string{"etc/tls/ca.crt", "etc/tls/tls.crt", "etc/tls/tls.key", "etc/amqp-ca/ca.crt"} {
		if files[f] != "PEM of /"+f {
			t.Errorf("%s = %q", f, files[f])
		}
	}
	if files["etc/info/name"] != "orders-7d9" {
		t.Errorf("a downwardAPI file names the workload, not the plug pod: %q", files["etc/info/name"])
	}
	if after := countRequests(fa, "POST /api/v1/namespaces/"+testNS+"/pods"); after != before {
		t.Errorf("files-of started another reader pod (%d creates, was %d)", after, before)
	}
}

func countRequests(fa *fakeAPIServer, prefix string) int {
	n := 0
	for _, r := range fa.requests() {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func tarFiles(t *testing.T, tb []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(tb))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		out[h.Name] = string(b)
	}
}

// A workload whose mount helper is up reads through it: the helper is the
// workload's clone, carrying its spec from the start, and no reader pod is
// started beside it.
func TestK8sDistrolessMountHelperCarriesTheSpec(t *testing.T) {
	fa := seedDistroless(t)
	fa.edit("pods", "orders-7d9", func(o map[string]any) {
		spec := anyMap(o["spec"])
		spec["volumes"] = append(anySlice(spec["volumes"]), map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": "fd-data"}})
		c := anyMap(anySlice(spec["containers"])[0])
		c["volumeMounts"] = append(anySlice(c["volumeMounts"]), map[string]any{"name": "data", "mountPath": "/data"})
	})
	fa.add("persistentvolumeclaims", k8sObject("PersistentVolumeClaim", "fd-data", nil, nil, map[string]any{"accessModes": []string{"ReadWriteOnce"}}))
	t.Setenv(mountAllowEnv, "")
	helper := mountHelperName("orders", "fd-data", "41020")
	if said := verbReply(t, func() { k8sMountVolume(testNS, "orders", "fd-data", "41020", hexPass) }); said != mountReply(helper, hexPass) {
		t.Fatalf("mount answered %q", said)
	}
	h := fa.get("pods", helper)
	spec := anyMap(h["spec"])
	c := anyMap(anySlice(spec["containers"])[0])
	if anyMap(anyMap(h["metadata"])["annotations"])[carriesSpecAnn] != "server" || anyMap(anyMap(h["metadata"])["annotations"])[sessionOwnerLabel] == nil {
		t.Fatalf("annotations: %v", anyMap(h["metadata"])["annotations"])
	}
	var names []string
	for _, e := range anySlice(c["env"]) {
		names = append(names, anyMap(e)["name"].(string))
	}
	if names[0] != "POSTGRES_PASSWORD" || !strings.HasPrefix(names[len(names)-1], "PLUG_SMB_") {
		t.Errorf("env order %v: the workload's first, the helper's own last, so they win", names)
	}
	var vols []string
	for _, v := range anySlice(spec["volumes"]) {
		vols = append(vols, anyMap(v)["name"].(string))
	}
	if !reflect.DeepEqual(vols, []string{"vol", plugBinVolume, "tls", "amqp-ca", "info"}) {
		t.Errorf("volumes %v: the claim it serves, the binary's, then the API-backed ones", vols)
	}
	if c["image"] != "example/orders@"+testDigest || spec["nodeName"] != "node-a" {
		t.Errorf("image %v on %v: the workload's, on its node", c["image"], spec["nodeName"])
	}

	fa.execAnswers(helperBinary+" cat /proc/self/environ", readerEnviron)
	if got := envMap(k8sEnvOf(testNS, "orders")); got["POD_NAME"] != "orders-7d9" || got["APP_JWKS_URL"] == "" {
		t.Fatalf("env through the helper: %v", got)
	}
	if fa.get("pods", readerPodName("orders")) != nil {
		t.Fatal("a reader pod was started beside a helper that carries the spec")
	}
	for _, r := range fa.requests() {
		if strings.Contains(r, "/pods/"+helper+"/exec?") && !strings.Contains(r, "container=mount") {
			t.Errorf("read in the wrong container: %s", r)
		}
	}
}

// A workload with a shell is read where it runs, as before: no reader pod.
// Its mount helper is its clone all the same, which is how it runs as the
// workload's user.
func TestK8sWorkloadWithAShellIsReadInPlace(t *testing.T) {
	fa := newFakeAPIServer(t, testNS, testPodIP)
	envNotes = nil
	t.Cleanup(func() { envNotes = nil })
	t.Setenv(mountAllowEnv, "")
	seedK8sWorkload(fa, nil, nil)
	fa.execAnswers("cat /proc/1/environ", "A=1\x00")
	if got := k8sEnvOf(testNS, "db"); !reflect.DeepEqual(got, []string{"A=1"}) || len(envNotes) != 0 {
		t.Fatalf("env %v notes %q", got, envNotes)
	}
	helper := mountHelperName("db", "pgdata", "41020")
	verbReply(t, func() { k8sMountVolume(testNS, "db", "pgdata", "41020", hexPass) })
	if ann := anyMap(anyMap(fa.get("pods", helper)["metadata"])["annotations"]); ann[carriesSpecAnn] != "db" {
		t.Fatalf("the helper is the clone of the container that mounts the volume: %v", ann)
	}
	for _, r := range fa.requests() {
		if strings.HasPrefix(r, "POST") && strings.Contains(r, "/pods") && !strings.Contains(r, helper) && strings.Contains(r, "plug-read") {
			t.Fatalf("a reader pod for a workload with a shell: %s", r)
		}
	}
	if fa.get("pods", readerPodName("db")) != nil {
		t.Fatal("a reader pod for a workload with a shell")
	}
}

// No plug pod to be had (the RBAC refuses pods: create): the spec, resolved
// as the kubelet would, with what it cannot know named, the right that would
// fill it named too, and an envFrom never passed over in silence.
func TestK8sEnvOfSpecFallbackResolvesWhatThePodSays(t *testing.T) {
	fa := seedDistroless(t)
	fa.refuse = func(method, path string) (int, string) {
		if method == "POST" && strings.HasSuffix(path, "/pods") {
			return 403, `pods is forbidden: User "system:serviceaccount:shop:plug" cannot create resource "pods"`
		}
		return 0, ""
	}
	got := envMap(k8sEnvOf(testNS, "orders"))
	want := map[string]string{
		"POSTGRES_PASSWORD":        "",
		"POD_NAME":                 "orders-7d9",
		"POD_NAMESPACE":            "shop",
		"MEM_MB":                   "256",
		"OTEL_RESOURCE_ATTRIBUTES": "k8s.pod.name=orders-7d9,cost=$5",
		"AMQP_CA_FILE":             "/etc/amqp-ca/ca.crt",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env:\n got %v\nwant %v", got, want)
	}
	said := strings.Join(envNotes, "\n")
	for _, w := range []string{
		"pods: create",
		"empty because they come from a Secret or ConfigMap: POSTGRES_PASSWORD",
		"not applied, every variable they hold is missing: envFrom ConfigMap orders-env",
	} {
		if !strings.Contains(said, w) {
			t.Errorf("notes lack %q:\n%s", w, said)
		}
	}
	if strings.Contains(said, "s3cret") {
		t.Fatal("a value in a note")
	}
}

// A reader pod the kubelet cannot start is given up at once, in the kubelet's
// own words: a Secret the spec names that is not there, the workload's image
// it cannot pull, the agent's image the init container cannot pull, an init
// container that failed its copy. Still pulling is no failure.
func TestK8sWaitReaderPodSaysWhyItCannotStart(t *testing.T) {
	waiting := func(reason, msg string) map[string]any {
		return map[string]any{"name": "x", "state": map[string]any{"waiting": map[string]any{"reason": reason, "message": msg}}}
	}
	for _, tc := range []struct {
		name         string
		init, main   map[string]any
		want         string
		phase        string
		stillWaiting bool
	}{
		{name: "a Secret missing", main: waiting("CreateContainerConfigError", `secret "pg" not found`),
			want: `CreateContainerConfigError: secret "pg" not found`},
		{name: "the workload's image", main: waiting("ImagePullBackOff", `Back-off pulling image "example/orders@sha256:..."`),
			want: `ImagePullBackOff: Back-off pulling image`},
		{name: "the agent's image", init: waiting("ErrImagePull", `failed to pull "example/plug:test": not found`),
			want: `its init container x, which brings the agent binary: ErrImagePull: failed to pull "example/plug:test"`},
		{name: "the copy failed", phase: "Failed", init: map[string]any{"name": "x", "state": map[string]any{
			"terminated": map[string]any{"reason": "Error", "exitCode": 1, "message": "copy-self: permission denied"}}},
			want: `failed (exit code 1): Error: copy-self: permission denied`},
		{name: "still pulling", main: waiting("ContainerCreating", ""), stillWaiting: true},
	} {
		fa := newFakeAPIServer(t, testNS, testPodIP)
		fa.add("pods", k8sObject("Pod", "plug-read-x", nil, nil, map[string]any{}))
		fa.edit("pods", "plug-read-x", func(o map[string]any) {
			st := map[string]any{"phase": "Pending"}
			if tc.phase != "" {
				st["phase"] = tc.phase
			}
			if tc.init != nil {
				st["initContainerStatuses"] = []any{tc.init}
			}
			if tc.main != nil {
				st["containerStatuses"] = []any{tc.main}
			}
			o["status"] = st
		})
		wait := 30 * time.Second
		if tc.stillWaiting {
			wait = 1 * time.Second
		}
		start := time.Now()
		err := k8sWaitReaderPod(testNS, "plug-read-x", wait)
		if tc.stillWaiting {
			if err == nil || !strings.Contains(err.Error(), "was not running after") {
				t.Errorf("%s: err = %v, want a wait to the end", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) || time.Since(start) > 5*time.Second {
			t.Errorf("%s: err = %v after %s, want %q at once", tc.name, err, time.Since(start), tc.want)
		}
	}
}

// A second read of the same workload reuses its reader pod and pushes its
// expiry back; the sweep removes one past its expiry and leaves the others.
func TestReaderPodIsReusedAndExpires(t *testing.T) {
	fa := seedDistroless(t)
	fa.execAnswers(helperBinary+" cat /proc/self/environ", readerEnviron)
	k8sEnvOf(testNS, "orders")
	name := readerPodName("orders")
	fa.edit("pods", name, func(o map[string]any) {
		anyMap(anyMap(o["metadata"])["annotations"])[readerExpiresAnn] = "1"
	})
	k8sEnvOf(testNS, "orders")
	if n := countRequests(fa, "POST /api/v1/namespaces/"+testNS+"/pods"); n != 1 {
		t.Fatalf("%d reader pods started for two reads", n)
	}
	exp := anyMap(anyMap(fa.get("pods", name)["metadata"])["annotations"])[readerExpiresAnn]
	if exp == "1" {
		t.Fatal("the reuse did not push the expiry back")
	}

	k8sSweepReaderPods(testNS, time.Now())
	if fa.get("pods", name) == nil {
		t.Fatal("the sweep removed a reader pod before its expiry")
	}
	k8sSweepReaderPods(testNS, time.Now().Add(readerTTL+time.Minute))
	if fa.get("pods", name) != nil {
		t.Fatal("the sweep left an expired reader pod, and the Secrets it holds")
	}
	if fa.get("pods", "orders-7d9") == nil {
		t.Fatal("the sweep removed the workload")
	}
}

// What a plug pod copies, and what it leaves: a volume named like one of its
// own (the claim's vol, the binary's plug-bin) is renamed with its mounts; the
// token, /mnt/vol and /.plug are never mounted over; a claim, an emptyDir, a
// hostPath are not carried. Of the securityContexts, the identity alone.
func TestWorkloadSpecOfKeepsThePlugPodWhole(t *testing.T) {
	pod := map[string]any{"spec": map[string]any{
		"serviceAccountName": "sa",
		"nodeName":           "node-c",
		"securityContext":    map[string]any{"runAsUser": float64(1000), "seLinuxOptions": map[string]any{"level": "s0"}},
		"volumes": []any{
			map[string]any{"name": "vol", "secret": map[string]any{"secretName": "s"}},
			map[string]any{"name": "cm", "configMap": map[string]any{"name": "c"}},
			map[string]any{"name": "bin", "configMap": map[string]any{"name": "b"}},
			map[string]any{"name": plugBinVolume, "configMap": map[string]any{"name": "p"}},
			map[string]any{"name": "pvc", "persistentVolumeClaim": map[string]any{"claimName": "x"}},
			map[string]any{"name": "host", "hostPath": map[string]any{"path": "/x"}},
			map[string]any{"name": "tok", "projected": map[string]any{"sources": []any{}}},
		},
		"containers": []any{map[string]any{
			"name":            "app",
			"image":           "example/app:3",
			"securityContext": map[string]any{"runAsGroup": float64(10), "readOnlyRootFilesystem": true},
			"volumeMounts": []any{
				map[string]any{"name": "vol", "mountPath": "/etc/app"},
				map[string]any{"name": "cm", "mountPath": "/mnt/vol/conf"},
				map[string]any{"name": "cm", "mountPath": "/etc/conf", "subPath": "app.yaml"},
				map[string]any{"name": "bin", "mountPath": "/usr/local"},
				map[string]any{"name": plugBinVolume, "mountPath": "/.plug/x"},
				map[string]any{"name": plugBinVolume, "mountPath": "/etc/plug"},
				map[string]any{"name": "pvc", "mountPath": "/data"},
				map[string]any{"name": "host", "mountPath": "/host"},
				map[string]any{"name": "tok", "mountPath": "/var/run/secrets/kubernetes.io/serviceaccount"},
			},
		}},
	}}
	w := workloadSpecOf(pod, "app")
	var vols, mounts []string
	for _, v := range w.volumes {
		vols = append(vols, asString(asMap(v)["name"]))
	}
	for _, m := range w.mounts {
		mounts = append(mounts, asString(asMap(m)["name"])+"@"+asString(asMap(m)["mountPath"]))
	}
	if !reflect.DeepEqual(vols, []string{"w0-vol", "cm", "bin", "w0-plug-bin"}) ||
		!reflect.DeepEqual(mounts, []string{"w0-vol@/etc/app", "cm@/etc/conf", "bin@/usr/local", "w0-plug-bin@/etc/plug"}) {
		t.Fatalf("volumes %v, mounts %v", vols, mounts)
	}
	if asString(asMap(w.mounts[1])["subPath"]) != "app.yaml" || w.serviceAccount != "sa" || w.container != "app" {
		t.Fatalf("a mount's own fields travel with it: %v, sa %q", w.mounts[1], w.serviceAccount)
	}
	if w.image != "example/app:3" || w.node != "node-c" ||
		!reflect.DeepEqual(w.podSC, map[string]any{"runAsUser": float64(1000)}) || !reflect.DeepEqual(w.containerSC, map[string]any{"runAsGroup": float64(10)}) {
		t.Fatalf("image %q node %q, identity %v / %v", w.image, w.node, w.podSC, w.containerSC)
	}
	if asString(asMap(pod["spec"].(map[string]any)["volumes"].([]any)[0])["name"]) != "vol" {
		t.Fatal("the workload's pod was changed")
	}
}

// The init container's copy: the binary whole at the destination, executable
// by whoever the workload runs as, no half-written file left beside it.
func TestCopySelf(t *testing.T) {
	src := filepath.Join(t.TempDir(), "plug-agent")
	if err := os.WriteFile(src, []byte("\x7fELF the agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "plug-agent")
	if err := copySelf(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "\x7fELF the agent" {
		t.Fatalf("copied %q", b)
	}
	if st, err := os.Stat(dst); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o755) {
		t.Fatalf("mode %v (%v), want 0755", st.Mode(), err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("left beside it: %v", entries)
	}
	// Again, over the first copy (a restarted init container).
	if err := copySelf(src, dst); err != nil {
		t.Fatalf("a second copy: %v", err)
	}
	if err := copySelf(filepath.Join(dir, "absent"), filepath.Join(dir, "out")); err == nil {
		t.Fatal("a copy of nothing succeeded")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("a failed copy left %v", entries)
	}
	var errb bytes.Buffer
	if code := helperCopySelf(nil, &errb); code != 2 || !strings.Contains(errb.String(), "usage") {
		t.Fatalf("no destination: %d %q", code, errb.String())
	}
}

// The kubelet's rules, on their own.
func TestKubeletEnvRules(t *testing.T) {
	vars := map[string]string{"A": "1", "B": "two"}
	lookup := func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
	for in, want := range map[string]string{
		"$(A)-$(B)":  "1-two",
		"$$(A)":      "$(A)",
		"$(NOPE)":    "$(NOPE)",
		"cost $5 $":  "cost $5 $",
		"x$(A":       "x$(A",
		"plain":      "plain",
		"$(A)$$$(B)": "1$two",
	} {
		if got := kubeExpand(in, lookup); got != want {
			t.Errorf("kubeExpand(%q) = %q, want %q", in, got, want)
		}
	}
	c := map[string]any{"resources": map[string]any{
		"limits":   map[string]any{"cpu": "1500m", "memory": "1Gi"},
		"requests": map[string]any{"cpu": "250m", "memory": "200M"},
	}}
	for _, tc := range []struct{ res, div, want string }{
		{"limits.cpu", "", "2"},
		{"limits.cpu", "1m", "1500"},
		{"requests.cpu", "", "1"},
		{"limits.memory", "1Mi", "1024"},
		{"requests.memory", "1Mi", "191"},
		{"requests.memory", "", "200000000"},
	} {
		if got, ok := resourceFieldRefValue(c, tc.res, tc.div); !ok || got != tc.want {
			t.Errorf("%s / %q = %q (%v), want %s", tc.res, tc.div, got, ok, tc.want)
		}
	}
	if _, ok := resourceFieldRefValue(c, "limits.ephemeral-storage", ""); ok {
		t.Error("an unset limit is the node's, not on the pod")
	}
	pod := map[string]any{
		"metadata": map[string]any{"name": "p", "namespace": "ns", "uid": "u1",
			"labels": map[string]any{"b": "2", "a": `x"y`}, "annotations": map[string]any{"k": "v"}},
		"spec":   map[string]any{"nodeName": "n", "serviceAccountName": "sa"},
		"status": map[string]any{"podIP": "10.0.0.1", "hostIP": "192.0.2.1", "podIPs": []any{map[string]any{"ip": "10.0.0.1"}, map[string]any{"ip": "fd00::1"}}},
	}
	for path, want := range map[string]string{
		"metadata.name": "p", "metadata.namespace": "ns", "metadata.uid": "u1", "spec.nodeName": "n",
		"spec.serviceAccountName": "sa", "status.podIP": "10.0.0.1", "status.hostIP": "192.0.2.1",
		"status.podIPs": "10.0.0.1,fd00::1", "metadata.labels['b']": "2", "metadata.annotations['k']": "v",
		"metadata.labels": `a="x\"y"` + "\n" + `b="2"`,
	} {
		if got, ok := fieldRefValue(pod, path); !ok || got != want {
			t.Errorf("fieldRef %s = %q (%v), want %q", path, got, ok, want)
		}
	}
	if _, ok := fieldRefValue(pod, "spec.unknown"); ok {
		t.Error("an unknown fieldPath resolved")
	}
}

// The agent binary is the plug pod's cat and ls: the shapes readMountedFiles
// reads, on the layout the kubelet writes a Secret in (keys linked through
// ..data into a dated directory).
func TestHelperCatAndLs(t *testing.T) {
	dir := t.TempDir()
	dated := filepath.Join(dir, "..2026_12_04")
	if err := os.MkdirAll(filepath.Join(dated, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dated, "tls.crt"), []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dated, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	for _, l := range [][2]string{{"..data/tls.crt", "tls.crt"}, {"..data/sub", "sub"}} {
		if err := os.Symlink(l[0], filepath.Join(dir, l[1])); err != nil {
			t.Fatal(err)
		}
	}
	var out, errb bytes.Buffer
	if code := helperLs([]string{"-1ApL", dir}, &out, &errb); code != 0 {
		t.Fatalf("ls: %d %s", code, errb.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	sort.Strings(lines)
	if want := []string{"..2026_12_04/", "..data/", "sub/", "tls.crt"}; !reflect.DeepEqual(lines, want) {
		t.Fatalf("ls = %q, want %q", lines, want)
	}
	out.Reset()
	file := filepath.Join(dir, "tls.crt")
	if code := helperLs([]string{"-1ApL", file}, &out, &errb); code != 0 || strings.TrimSpace(out.String()) != file {
		t.Fatalf("ls of a file = %q", out.String())
	}
	out.Reset()
	if code := helperCat([]string{file}, &out, &errb); code != 0 || out.String() != "PEM" {
		t.Fatalf("cat = %q (%d)", out.String(), code)
	}
	errb.Reset()
	if code := helperCat([]string{filepath.Join(dir, "absent")}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "absent") {
		t.Fatalf("cat of a missing file: %d %q", code, errb.String())
	}
	if code := helperLs([]string{"-1ApL", filepath.Join(dir, "absent")}, &out, &errb); code == 0 {
		t.Fatal("ls of a missing path succeeded")
	}
}
