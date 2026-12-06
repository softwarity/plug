package agent

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The workload's share: one clone per session serving everything the
// workload mounts that plug hands over, under one root, as one share.

// sharePod is a workload with every kind of mount the share decides about:
// API-backed files (a Secret, a ConfigMap by subPath, a downwardAPI volume, a
// projected token), the ServiceAccount token, a ConfigMap where the clone
// keeps its own files, claims in two containers, a ReadWriteOncePod one, and
// an emptyDir.
func sharePod() k8sPodObject {
	return k8sPodObject{
		"metadata": map[string]any{"name": "orders-7d9", "namespace": "shop", "labels": map[string]any{"app": "orders"}},
		"spec": map[string]any{
			"nodeName":        "node-a",
			"securityContext": map[string]any{"runAsUser": float64(1000), "fsGroup": float64(1000)},
			"volumes": []any{
				map[string]any{"name": "tls", "secret": map[string]any{"secretName": "orders-tls"}},
				map[string]any{"name": "cfg", "configMap": map[string]any{"name": "orders-cfg"}},
				map[string]any{"name": "info", "downwardAPI": map[string]any{"items": []any{
					map[string]any{"path": "name", "fieldRef": map[string]any{"fieldPath": "metadata.name"}},
					map[string]any{"path": "mem", "resourceFieldRef": map[string]any{"containerName": "server", "resource": "limits.memory", "divisor": "1Mi"}},
				}}},
				map[string]any{"name": "vault", "projected": map[string]any{"sources": []any{
					map[string]any{"serviceAccountToken": map[string]any{"audience": "vault", "path": "token"}},
					map[string]any{"downwardAPI": map[string]any{"items": []any{
						map[string]any{"path": "labels", "fieldRef": map[string]any{"fieldPath": "metadata.labels"}},
					}}},
				}}},
				map[string]any{"name": "kube-api-access-x", "projected": map[string]any{"sources": []any{
					map[string]any{"downwardAPI": map[string]any{"items": []any{
						map[string]any{"path": "namespace", "fieldRef": map[string]any{"fieldPath": "metadata.namespace"}},
					}}},
				}}},
				map[string]any{"name": "odd", "configMap": map[string]any{"name": "odd"}},
				map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": "orders-data"}},
				map[string]any{"name": "logs", "persistentVolumeClaim": map[string]any{"claimName": "orders-logs"}},
				map[string]any{"name": "solo", "persistentVolumeClaim": map[string]any{"claimName": "orders-solo"}},
				map[string]any{"name": "scratch", "emptyDir": map[string]any{}},
			},
			"containers": []any{
				map[string]any{
					"name":      "server",
					"image":     "example/orders:1",
					"resources": map[string]any{"limits": map[string]any{"memory": "256Mi"}},
					"volumeMounts": []any{
						map[string]any{"name": "tls", "mountPath": "/etc/tls", "readOnly": true},
						map[string]any{"name": "cfg", "mountPath": "/etc/app/app.yaml", "subPath": "app.yaml"},
						map[string]any{"name": "info", "mountPath": "/etc/info"},
						map[string]any{"name": "vault", "mountPath": "/var/run/secrets/tokens"},
						map[string]any{"name": "kube-api-access-x", "mountPath": "/var/run/secrets/kubernetes.io/serviceaccount"},
						map[string]any{"name": "odd", "mountPath": "/mnt/vol/conf"},
						map[string]any{"name": "data", "mountPath": "/data"},
						map[string]any{"name": "solo", "mountPath": "/solo"},
						map[string]any{"name": "scratch", "mountPath": "/tmp"},
					},
				},
				map[string]any{
					"name":  "shipper",
					"image": "example/shipper:1",
					"volumeMounts": []any{
						map[string]any{"name": "logs", "mountPath": "/logs"},
						map[string]any{"name": "data", "mountPath": "/data"},
					},
				},
			},
		},
	}
}

// sharePodMounts is what projectableMounts sees of sharePod's first container.
var sharePodMounts = []string{"/etc/tls", "/etc/app/app.yaml", "/etc/info", "/var/run/secrets/tokens", "/mnt/vol/conf"}

func soloIsRWOP(claim string) []string {
	if claim == "orders-solo" {
		return []string{"ReadWriteOncePod"}
	}
	return []string{"ReadWriteOnce"}
}

// The plan: every file mount the clone carries, the data volumes but the one
// the session leaves out and the one no second pod may mount, each refusal
// said; never the ServiceAccount token, never an emptyDir.
func TestPlanShare(t *testing.T) {
	w := workloadSpecOf(sharePod(), "server")
	plan := planShare(w, sharePodMounts, map[string]bool{"/logs": true}, soloIsRWOP)
	if want := []string{"/etc/tls", "/etc/app/app.yaml", "/etc/info", "/var/run/secrets/tokens"}; !reflect.DeepEqual(plan.files, want) {
		t.Errorf("files %v, want %v", plan.files, want)
	}
	// --no-mount=/etc/app,/var/run leaves out the files at or under them too.
	if p := planShare(w, sharePodMounts, map[string]bool{"/etc/app": true, "/var/run": true}, soloIsRWOP); !reflect.DeepEqual(p.files, []string{"/etc/tls", "/etc/info"}) {
		t.Errorf("files %v, want /etc/tls and /etc/info", p.files)
	}
	var vols []string
	for _, v := range plan.volumes {
		vols = append(vols, v.path+"="+v.claim)
	}
	if !reflect.DeepEqual(vols, []string{"/data=orders-data"}) {
		t.Errorf("volumes %v, want /data only (/logs left out, /solo ReadWriteOncePod)", vols)
	}
	notes := strings.Join(plan.notes, "\n")
	if len(plan.notes) != 2 || !strings.Contains(notes, "/mnt/vol/conf: not served live") || !strings.Contains(notes, "/solo: claim orders-solo is ReadWriteOncePod") {
		t.Errorf("notes %q", plan.notes)
	}

	// Without --no-mount the second container's claim is served too, once
	// per path even when two containers mount it.
	all := planShare(w, sharePodMounts, nil, soloIsRWOP)
	vols = nil
	for _, v := range all.volumes {
		vols = append(vols, v.path)
	}
	if !reflect.DeepEqual(vols, []string{"/data", "/logs"}) {
		t.Errorf("volumes %v, want /data and /logs", vols)
	}
	if empty := planShare(workloadSpec{}, nil, nil, soloIsRWOP); !empty.empty() || shareReply("", hexPass, empty) != "none" {
		t.Errorf("nothing to serve answers none, got %q", shareReply("", hexPass, empty))
	}
}

// The clone that serves the share: each file mount a second time under the
// live root, read-only; each data volume there as the workload mounts it,
// read-write; mount-serve on the live root, the owner of the first data volume
// as the identity a root start takes; labelled and annotated as a mount helper
// the verbs, the dial and the sweep know.
func TestWorkloadSharePodLayout(t *testing.T) {
	w := workloadSpecOf(sharePod(), "server")
	plan := planShare(w, sharePodMounts, map[string]bool{"/logs": true}, soloIsRWOP)
	helper := mountHelperName("orders", mountWorkloadVolume, "41020")
	pod := k8sWorkloadSharePod("shop", helper, "orders", "example/plug:test", "10.0.0.5:41020", hexPass, []string{"10.0.0.5"}, w, plan)

	spec := anyMap(pod["spec"])
	c := anyMap(looseSlice(spec["containers"])[0])
	if cmd := c["command"].([]string); !reflect.DeepEqual(cmd, []string{helperBinary, "mount-serve"}) {
		t.Errorf("command %v", cmd)
	}
	live := map[string]map[string]any{}
	atPath := map[string]bool{}
	for _, m := range looseSlice(c["volumeMounts"]) {
		mm := anyMap(m)
		p := mm["mountPath"].(string)
		if strings.HasPrefix(p, liveRoot+"/") {
			live[strings.TrimPrefix(p, liveRoot)] = mm
		} else {
			atPath[p] = true
		}
	}
	for _, f := range []string{"/etc/tls", "/etc/app/app.yaml", "/etc/info", "/var/run/secrets/tokens"} {
		if m := live[f]; m == nil || m["readOnly"] != true {
			t.Errorf("file mount %s under the live root: %v, want read-only", f, m)
		}
		if !atPath[f] {
			t.Errorf("file mount %s is also at its own path in the clone, which env-of and files-of read", f)
		}
	}
	if live["/etc/app/app.yaml"]["subPath"] != "app.yaml" {
		t.Errorf("a subPath mount keeps its subPath: %v", live["/etc/app/app.yaml"])
	}
	if m := live["/data"]; m == nil || m["readOnly"] != nil || m["name"] != "data" {
		t.Errorf("data volume under the live root: %v, want read-write, the claim's volume", m)
	}
	for _, out := range []string{"/logs", "/solo", "/tmp", "/mnt/vol/conf", "/var/run/secrets/kubernetes.io/serviceaccount"} {
		if live[out] != nil {
			t.Errorf("%s served, want it left out", out)
		}
	}
	var vols []string
	for _, v := range looseSlice(spec["volumes"]) {
		vm := anyMap(v)
		vols = append(vols, vm["name"].(string))
		if vm["name"] == "info" {
			items := looseSlice(anyMap(vm["downwardAPI"])["items"])
			for _, it := range items {
				ref := anyMap(anyMap(it)["fieldRef"])["fieldPath"].(string)
				if !strings.HasPrefix(ref, "metadata.annotations['"+downwardAnnPrefix) || anyMap(it)["resourceFieldRef"] != nil {
					t.Errorf("downward item %v, want it pointed at the plug pod's annotation", it)
				}
			}
		}
	}
	if !reflect.DeepEqual(vols, []string{"data", plugBinVolume, "tls", "cfg", "info", "vault"}) {
		t.Errorf("volumes %v", vols)
	}
	env := map[string]string{}
	for _, e := range looseSlice(c["env"]) {
		v, _ := anyMap(e)["value"].(string)
		env[anyMap(e)["name"].(string)] = v
	}
	if env[smbRootEnv] != liveRoot || env[smbOwnerOfEnv] != liveRoot+"/data" || env[smbPassEnv] != hexPass {
		t.Errorf("env %v", env)
	}
	meta := anyMap(pod["metadata"])
	labels := meta["labels"].(map[string]string)
	ann := anyMap(meta["annotations"])
	if labels[mountLabel] != "1" || labels[mountOfLabel] != "orders" || labels[mountVolumeLabel] != "workload" || labels[mountHelperLabel] != helper {
		t.Errorf("labels %v", labels)
	}
	if ann[mountVolumeLabel] != mountWorkloadVolume || ann[sessionOwnerLabel] != "10.0.0.5:41020" || ann[carriesSpecAnn] != "server" {
		t.Errorf("annotations %v", ann)
	}
	// The workload's downward values, as the kubelet will write them.
	vals := map[string]bool{}
	for k, v := range ann {
		if strings.HasPrefix(k, downwardAnnPrefix) {
			vals[v.(string)] = true
		}
	}
	if !vals["orders-7d9"] || !vals["256"] || !vals[`app="orders"`] || len(vals) != 3 {
		t.Errorf("downward annotations %v: the workload's name, limit and labels, nothing for the token's own projection", ann)
	}

	reply := shareReply(helper, hexPass, plan)
	lines := strings.Split(reply, "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "# ") ||
		lines[2] != mountReply(helper, hexPass)+" file=/etc/tls file=/etc/app/app.yaml file=/etc/info file=/var/run/secrets/tokens volume=/data" {
		t.Errorf("reply %q", reply)
	}
}

// A downwardAPI item the workload's pod has no value for stays as written: a
// limit it does not set is the node's allocatable, the same node.
func TestDownwardItemsLeaveWhatThePodCannotSay(t *testing.T) {
	pod := sharePod()
	vol := map[string]any{"name": "x", "downwardAPI": map[string]any{"items": []any{
		map[string]any{"path": "cpu", "resourceFieldRef": map[string]any{"containerName": "server", "resource": "limits.cpu"}},
	}}}
	var w workloadSpec
	w.downwardItems(vol, pod, podContainer(pod, "server"))
	it := anyMap(looseSlice(anyMap(vol["downwardAPI"])["items"])[0])
	if it["resourceFieldRef"] == nil || it["fieldRef"] != nil || len(w.downward) != 0 {
		t.Errorf("item %v, annotations %v: left as written", it, w.downward)
	}
}

func TestMountWorkloadVerbValidates(t *testing.T) {
	for _, c := range [][]string{
		{"mount-workload"},
		{"mount-workload", "orders"},
		{"mount-workload", "orders", "41020"},
		{"mount-workload", "Orders", "41020", hexPass},
		{"mount-workload", "orders", "x", hexPass},
		{"mount-workload", "orders", "41020", "short"},
		{"mount-workload", "orders", "41020", hexPass, "data"},
		{"mount-workload", "orders", "41020", hexPass, "/a,/b/../c"},
		{"mount-workload", "orders", "41020", hexPass, "/a", "extra"},
	} {
		if r := refusalFor(t, c...); !strings.HasPrefix(r, "error: ") || strings.Contains(r, "unsupported") {
			t.Errorf("%v: expected a refusal, got %q", c, r)
		}
	}
	// Where the verb has no share to give (Swarm, for now; no orchestrator at
	// all here) it says it does not apply, which the client takes as "the
	// volumes one by one, the files copied", without a word.
	old := dockerSock
	dockerSock = filepath.Join(t.TempDir(), "no-docker.sock")
	defer func() { dockerSock = old }()
	if r := refusalFor(t, "mount-workload", "orders", "41020", hexPass, "/logs"); !strings.HasPrefix(r, "error: unsupported:") {
		t.Errorf("with no share to give: %q", r)
	}
}

// Against the API: the share is created as the workload's clone with its
// Service, answers what it serves, and is the plug pod a distroless env-of
// reads through for the rest of the session, image-only paths left out by
// what the image itself declares.
func TestK8sMountWorkloadServesTheShareAndReadsThroughIt(t *testing.T) {
	fa := seedDistroless(t)
	fa.edit("pods", "orders-7d9", func(o map[string]any) {
		spec := anyMap(o["spec"])
		spec["volumes"] = append(anySlice(spec["volumes"]), map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": "orders-data"}})
		c := anyMap(anySlice(spec["containers"])[0])
		c["volumeMounts"] = append(anySlice(c["volumeMounts"]), map[string]any{"name": "data", "mountPath": "/data"})
	})
	fa.add("persistentvolumeclaims", k8sObject("PersistentVolumeClaim", "orders-data", nil, nil, map[string]any{"accessModes": []string{"ReadWriteOnce"}}))
	t.Setenv(mountAllowEnv, "")

	helper := mountHelperName("orders", mountWorkloadVolume, "41020")
	said := verbReply(t, func() { k8sMountWorkload(testNS, "orders", "41020", hexPass, nil) })
	if want := mountReply(helper, hexPass) + " file=/etc/tls file=/etc/amqp-ca file=/etc/info volume=/data"; said != want {
		t.Fatalf("answered %q, want %q", said, want)
	}
	if fa.get("pods", helper) == nil {
		t.Fatal("no share pod")
	}
	if _, ok := fa.service(helper); !ok {
		t.Fatal("no Service in front of the share")
	}

	// env-of through it: the workload has no cat, the share carries its spec.
	fa.execAnswers(helperBinary+" cat /proc/self/environ",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt\x00AMQP_CA_FILE=/etc/amqp-ca/ca.crt\x00DATA_HOME=/data/orders\x00"+
			"ORDERS_CONF=/opt/orders/conf.yaml\x00POD_NAME=x\x00")
	fa.execAnswers(helperBinary+" cat "+imageEnvFile,
		"PATH=/bin\x00SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt\x00DATA_HOME=/data/orders\x00ORDERS_CONF=/opt/orders/conf.yaml\x00")
	got := envMap(envLines(k8sEnvOf(testNS, "orders")))
	if _, ok := got["SSL_CERT_FILE"]; ok {
		t.Errorf("SSL_CERT_FILE handed over: the image's own, naming a path of the image")
	}
	if _, ok := got["ORDERS_CONF"]; ok {
		t.Errorf("ORDERS_CONF handed over: the image's own, naming a path of the image")
	}
	if got["DATA_HOME"] != "/data/orders" || got["AMQP_CA_FILE"] != "/etc/amqp-ca/ca.crt" || got["POD_NAME"] != "orders-7d9" {
		t.Errorf("env %v: a path under a volume, a spec variable and the workload's own name stay", got)
	}
	if fa.get("pods", readerPodName("orders")) != nil {
		t.Error("a reader pod was started beside the share")
	}
	notes := strings.Join(envNotes, "\n")
	if !strings.Contains(notes, "left out ORDERS_CONF, SSL_CERT_FILE: set by the image to a path of the image") {
		t.Errorf("notes %q", envNotes)
	}

	// No workload behind the name: nothing to serve, no error.
	if said := verbReply(t, func() { k8sMountWorkload(testNS, "nobody", "41020", hexPass, nil) }); said != "none" {
		t.Errorf("no workload: %q", said)
	}
}

// The image-only rule, alone: only a variable the image alone sets, to an
// absolute path, outside what plug hands over, is left out.
func TestLeaveOutImagePaths(t *testing.T) {
	image := map[string]string{"SSL_CERT_FILE": "/etc/ssl/certs/ca.crt", "DATA_DIR": "/data/x", "MODE": "prod", "CONF": "/opt/app.yaml", "HOME": "/root"}
	spec := map[string]bool{"CONF": true}
	env := []string{"SSL_CERT_FILE=/etc/ssl/certs/ca.crt", "DATA_DIR=/data/x", "MODE=prod", "CONF=/opt/app.yaml", "HOME=/root", "CA=/run/secrets/ca"}
	kept, left := leaveOutImagePaths(env, imageOnlyByValue(image, spec), []string{"/data", "/run/secrets/"})
	if !reflect.DeepEqual(left, []string{"SSL_CERT_FILE"}) {
		t.Errorf("left out %v", left)
	}
	if want := []string{"DATA_DIR=/data/x", "MODE=prod", "CONF=/opt/app.yaml", "HOME=/root", "CA=/run/secrets/ca"}; !reflect.DeepEqual(kept, want) {
		t.Errorf("kept %v, want %v", kept, want)
	}
	// A value the container overrode is not the image's any more.
	if _, left := leaveOutImagePaths([]string{"SSL_CERT_FILE=/other"}, imageOnlyByValue(image, nil), nil); len(left) != 0 {
		t.Errorf("an overridden value left out: %v", left)
	}
}

// Kubernetes without the image's ENV: the spec's names decide, and an
// envFrom may have brought any key (no prefix) or the keys of its prefix.
func TestK8sImageOnlyBySpec(t *testing.T) {
	c := map[string]any{"env": []any{map[string]any{"name": "CONF"}}}
	only := k8sImageOnly(c, nil, false)
	if !only("SSL_CERT_FILE", "/x") || only("CONF", "/x") {
		t.Error("with no envFrom, what the spec does not name is the image's")
	}
	c["envFrom"] = []any{map[string]any{"prefix": "APP_", "configMapRef": map[string]any{"name": "a"}}}
	only = k8sImageOnly(c, nil, false)
	if !only("SSL_CERT_FILE", "/x") || only("APP_HOME", "/x") {
		t.Error("a prefixed envFrom may have brought its prefix's keys, no other")
	}
	c["envFrom"] = []any{map[string]any{"secretRef": map[string]any{"name": "s"}}}
	if k8sImageOnly(c, nil, false)("SSL_CERT_FILE", "/x") {
		t.Error("an envFrom without a prefix may have brought any key: nothing is the image's alone")
	}
	if !k8sImageOnly(c, map[string]string{"SSL_CERT_FILE": "/x"}, true)("SSL_CERT_FILE", "/x") {
		t.Error("with the image's ENV known, its value decides")
	}
}

// Compose: a container's variable whose value is still its image's, naming a
// path of the image, is left out; the secrets and the volumes stay.
func TestDockerEnvOfLeavesOutImagePaths(t *testing.T) {
	fe := newFakeEngine(t)
	self := composeAgent(fe)
	agentIs(t, self)
	c := fe.addContainer("shop-orders-1", true, nil, map[string][]string{"shop_default": {"orders"}})
	img := "sha256:" + fakeDigest(c.Image)
	fe.locked(func() {
		c.Env = []string{"SSL_CERT_FILE=/etc/ssl/certs/ca.crt", "DB_CA=/run/secrets/db-ca", "DATA=/srv/data/x", "MODE=dev", "CONF=/etc/mine.yaml"}
		c.Mounts = []dockerMount{{Type: "volume", Name: "data", Destination: "/srv/data"}}
		fe.images[img] = nil
		fe.imageConf[img] = map[string]any{"Env": []any{"SSL_CERT_FILE=/etc/ssl/certs/ca.crt", "DATA=/srv/data/x", "MODE=dev", "CONF=/etc/image.yaml"}}
	})
	old := envNotes
	envNotes = nil
	t.Cleanup(func() { envNotes = old })
	got := envMap(dockerEnvOf("orders"))
	if _, ok := got["SSL_CERT_FILE"]; ok || got["DB_CA"] != "/run/secrets/db-ca" || got["DATA"] != "/srv/data/x" || got["CONF"] != "/etc/mine.yaml" || got["MODE"] != "dev" {
		t.Errorf("env %v", got)
	}
	if len(envNotes) != 1 || !strings.Contains(envNotes[0], "left out SSL_CERT_FILE") {
		t.Errorf("notes %q", envNotes)
	}
}

// Swarm: the spec's SSL_CERT_FILE naming a mounted secret arrives; the
// image's own, when the spec sets none, is left out, on both reads.
func TestSwarmEnvOfLeavesOutImagePaths(t *testing.T) {
	digest := "sha256:" + fakeDigest("example/orders")
	imageEnv := []any{"PATH=/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt", "CACHE=/var/cache/orders"}
	run := func(t *testing.T, spec map[string]any, task bool) ([]string, []string) {
		fe := newFakeEngine(t)
		self := swarmAgent(t, fe)
		agentIs(t, self)
		svc := ordersService(fe, 1, spec)
		fe.locked(func() {
			fe.images["example/orders@"+digest] = nil
			fe.imageConf["example/orders@"+digest] = map[string]any{"Env": imageEnv}
		})
		if task {
			c := fe.addContainer("shop_orders.1.task", true, nil, nil)
			fe.addTask(svc.ID, "node-a", "running", c.ID)
			fe.locked(func() {
				c.Env = []string{"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt", "CACHE=/var/cache/orders", "MODE=test"}
			})
		}
		old := envNotes
		envNotes = nil
		t.Cleanup(func() { envNotes = old })
		return dockerEnvOf("orders"), envNotes
	}
	withSecret := map[string]any{
		"Image":   "example/orders:1@" + digest,
		"Env":     []string{"SSL_CERT_FILE=/run/secrets/tkosecret"},
		"Secrets": []any{map[string]any{"SecretName": "tkosecret", "File": map[string]any{"Name": "tkosecret"}}},
		"Mounts":  []any{map[string]any{"Type": "volume", "Source": "cache", "Target": "/var/cache/orders"}},
	}
	env, notes := run(t, withSecret, false)
	if got := envMap(env); got["SSL_CERT_FILE"] != "/run/secrets/tkosecret" || got["CACHE"] != "/var/cache/orders" || len(notes) != 0 {
		t.Errorf("spec SSL_CERT_FILE: env %v notes %v", env, notes)
	}
	bare := map[string]any{"Image": "example/orders:1@" + digest, "Env": []string{"MODE=test"}}
	for _, task := range []bool{false, true} {
		env, notes := run(t, bare, task)
		got := envMap(env)
		if _, ok := got["SSL_CERT_FILE"]; ok || got["MODE"] != "test" {
			t.Errorf("task %v: env %v", task, env)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], "CACHE, SSL_CERT_FILE") {
			t.Errorf("task %v: notes %v", task, notes)
		}
	}
}

// mount-serve's root: the volume's helper serves /mnt/vol and becomes its
// owner; the share serves the live root and becomes its first data volume's.
func TestServeRoot(t *testing.T) {
	if r, o := serveRoot("", ""); r != mountVolumePath || o != mountVolumePath {
		t.Errorf("volume helper: %s %s", r, o)
	}
	if r, o := serveRoot(liveRoot, ""); r != liveRoot || o != liveRoot {
		t.Errorf("share of files: %s %s", r, o)
	}
	if r, o := serveRoot(liveRoot, liveRoot+"/data"); r != liveRoot || o != liveRoot+"/data" {
		t.Errorf("share with a volume: %s %s", r, o)
	}
}

// The image-env init container's write: this process's environment, NUL
// separated, and never a failure, even where it cannot write.
func TestHelperEnvDump(t *testing.T) {
	t.Setenv("PLUG_TEST_IMAGE_ENV", "/etc/x")
	f := filepath.Join(t.TempDir(), "image.env")
	if code := helperEnvDump([]string{f}, os.Stderr); code != 0 {
		t.Fatalf("exit %d", code)
	}
	b, err := os.ReadFile(f)
	if err != nil || !strings.Contains("\x00"+string(b), "\x00PLUG_TEST_IMAGE_ENV=/etc/x\x00") {
		t.Fatalf("dump %q (%v)", b, err)
	}
	if code := helperEnvDump([]string{filepath.Join(t.TempDir(), "absent", "image.env")}, &strings.Builder{}); code != 0 {
		t.Errorf("an unwritable place still exits 0, got %d", code)
	}
}

// A Compose workload's share: ONE helper for the session, with every secret
// file of the container read-only and every data volume as the container has
// it, each at its own path under liveRoot, and mount-serve on liveRoot. Would
// have caught: a secret served writable, a tmpfs or a left-out path mounted,
// a share whose owner is the directory Docker made rather than the volume's.
func TestDockerMountWorkloadServesSecretsAndVolumesAsOneShare(t *testing.T) {
	fe := newFakeEngine(t)
	t.Setenv(mountAllowEnv, "")
	fe.addNetwork("shop_default", "bridge", true)
	agent := fe.addContainer("shop-plug-1", true, nil, map[string][]string{"shop_default": {"plug"}})
	self := selfInfo{id: agent.ID, name: "shop-plug-1", image: "example/plug:test",
		nets: []netRef{{name: "shop_default", attachable: true, addrs: []string{"172.18.0.5"}}}}
	db := fe.addContainer("shop-db-1", true, nil, map[string][]string{"shop_default": {"db"}})
	fe.setContainerMounts(db.ID,
		dockerMount{Type: "volume", Name: "pgdata", Source: "/var/lib/docker/volumes/pgdata/_data", Destination: "/var/lib/postgresql/data"},
		dockerMount{Type: "bind", Source: "/srv/shop/tls.pem", Destination: "/run/secrets/tls"},
		dockerMount{Type: "bind", Source: "/srv/shop/ca.pem", Destination: "/run/secrets/ca"},
		dockerMount{Type: "volume", Name: "cache", Destination: "/cache"},
		dockerMount{Type: "tmpfs", Destination: "/scratch"},
	)
	fe.setContainerUser(db.ID, "70:70")
	liveSessions(t)

	helper := mountHelperName("db", mountWorkloadVolume, "41020")
	said := verbReply(t, func() {
		dockerMountWorkload("db", "41020", hexPass, map[string]bool{"/cache": true}, self)
	})
	want := mountReply(helper, hexPass) + " file=/run/secrets/ca file=/run/secrets/tls volume=/var/lib/postgresql/data"
	if said != want {
		t.Fatalf("mount-workload answered %q, want %q", said, want)
	}
	c := fe.container(helper)
	if c == nil || !c.Running {
		t.Fatalf("no running helper: %v", c)
	}
	got := map[string]string{}
	for _, m := range c.HostMounts {
		ro := ""
		if m["ReadOnly"] == true {
			ro = " ro"
		}
		got[m["Target"].(string)] = m["Type"].(string) + " " + m["Source"].(string) + ro
	}
	wantMounts := map[string]string{
		liveRoot + "/run/secrets/ca":          "bind /srv/shop/ca.pem ro",
		liveRoot + "/run/secrets/tls":         "bind /srv/shop/tls.pem ro",
		liveRoot + "/var/lib/postgresql/data": "volume pgdata",
	}
	if !reflect.DeepEqual(got, wantMounts) {
		t.Errorf("the helper mounts %v, want %v", got, wantMounts)
	}
	if envValue(c.Env, smbRootEnv) != liveRoot || envValue(c.Env, smbOwnerOfEnv) != liveRoot+"/var/lib/postgresql/data" {
		t.Errorf("the helper serves liveRoot as the volume's owner, got %v", c.Env)
	}
	if c.Labels[mountVolumeLabel] != mountWorkloadVolume || c.Labels[mountOfLabel] != "db" || c.Labels[sessionOwnerLabel] != "shop-plug-1:41020" {
		t.Errorf("the helper is labelled as the session's share of db, got %v", c.Labels)
	}
	if c.User != "70:70" {
		t.Errorf("the helper runs as the workload declares (70:70), got %q", c.User)
	}
}

// Nothing to serve answers none, and no helper is started: a container with
// no secret and no volume, and a name no container answers to.
func TestDockerMountWorkloadWithNothingToServe(t *testing.T) {
	fe := newFakeEngine(t)
	fe.addNetwork("shop_default", "bridge", true)
	agent := fe.addContainer("shop-plug-1", true, nil, map[string][]string{"shop_default": {"plug"}})
	self := selfInfo{id: agent.ID, name: "shop-plug-1", image: "example/plug:test",
		nets: []netRef{{name: "shop_default", attachable: true, addrs: []string{"172.18.0.5"}}}}
	fe.addContainer("shop-web-1", true, nil, map[string][]string{"shop_default": {"web"}})
	liveSessions(t)
	for _, name := range []string{"web", "absent"} {
		if said := verbReply(t, func() { dockerMountWorkload(name, "41020", hexPass, nil, self) }); said != "none" {
			t.Errorf("%s: answered %q, want none", name, said)
		}
		if fe.container(mountHelperName(name, mountWorkloadVolume, "41020")) != nil {
			t.Errorf("%s: a helper was started for nothing", name)
		}
	}
}

// A Swarm service's share: ONE helper service carrying the service's own
// secrets and configs, each retargeted to its path under liveRoot with its
// owner and mode as declared, its data volume there too, on the node of the
// service's task, beside the password's secret. Would have caught: a bare
// secret target not put under /run/secrets, a bare config not at the root, a
// left-out path carried, the workload's secrets replacing the password's.
func TestSwarmMountWorkloadCarriesSecretsConfigsAndVolumes(t *testing.T) {
	fe := newFakeEngine(t)
	t.Setenv(mountAllowEnv, "")
	self := swarmAgent(t, fe)
	db := fe.addService("shop_db", nil, 1, map[string][]string{"shop_net": {"db"}})
	fe.setServiceMounts(db.ID, dockerMount{Type: "volume", Source: "pgdata", Destination: "/var/lib/postgresql/data"})
	fe.mu.Lock()
	cs := anyMap(anyMap(fe.findService(db.ID).Spec["TaskTemplate"])["ContainerSpec"])
	cs["Secrets"] = []any{
		map[string]any{"SecretID": "s1", "SecretName": "shop_tls", "File": map[string]any{"Name": "tls", "UID": "70", "GID": "70", "Mode": 0o400}},
		map[string]any{"SecretID": "s2", "SecretName": "shop_ca", "File": map[string]any{"Name": "/etc/app/ca.pem", "UID": "0", "GID": "0", "Mode": 0o444}},
		map[string]any{"SecretID": "s3", "SecretName": "shop_skip", "File": map[string]any{"Name": "/skip/me", "UID": "0", "GID": "0", "Mode": 0o444}},
	}
	cs["Configs"] = []any{
		map[string]any{"ConfigID": "c1", "ConfigName": "shop_conf", "File": map[string]any{"Name": "app.conf", "UID": "0", "GID": "0", "Mode": 0o444}},
	}
	fe.mu.Unlock()
	task := fe.addContainer("shop_db.1.task9", true, nil, nil)
	fe.addTask(db.ID, "node-b", "running", task.ID)
	fe.setServiceUser(db.ID, "70:70")
	liveSessions(t)

	helper := mountHelperName("db", mountWorkloadVolume, "41020")
	said := verbReply(t, func() { swarmMountWorkload("db", "41020", hexPass, map[string]bool{"/skip": true}, self) })
	want := mountReply(helper, hexPass) + " file=/app.conf file=/etc/app/ca.pem file=/run/secrets/tls volume=/var/lib/postgresql/data"
	if said != want {
		t.Fatalf("mount-workload answered %q, want %q", said, want)
	}
	s := fe.service(helper)
	if s == nil {
		t.Fatal("no helper service was created")
	}
	hcs := anyMap(anyMap(s.Spec["TaskTemplate"])["ContainerSpec"])
	files := map[string]string{}
	for _, kind := range []string{"Secrets", "Configs"} {
		for _, e := range anySlice(hcs[kind]) {
			f := anyMap(anyMap(e)["File"])
			name := asString(anyMap(e)["SecretName"]) + asString(anyMap(e)["ConfigName"])
			files[name] = asString(f["Name"]) + " " + asString(f["UID"])
		}
	}
	wantFiles := map[string]string{
		helper:      helper + " 70",
		"shop_tls":  liveRoot + "/run/secrets/tls 70",
		"shop_ca":   liveRoot + "/etc/app/ca.pem 0",
		"shop_conf": liveRoot + "/app.conf 0",
	}
	if !reflect.DeepEqual(files, wantFiles) {
		t.Errorf("the helper carries %v, want %v", files, wantFiles)
	}
	sp, _ := fe.spec(helper)
	hc := sp.TaskTemplate.ContainerSpec
	if len(hc.Mounts) != 1 || hc.Mounts[0]["Target"] != liveRoot+"/var/lib/postgresql/data" || hc.Mounts[0]["Source"] != "pgdata" {
		t.Errorf("the helper mounts the volume under liveRoot, got %v", hc.Mounts)
	}
	if envValue(hc.Env, smbRootEnv) != liveRoot || envValue(hc.Env, smbOwnerOfEnv) != liveRoot+"/var/lib/postgresql/data" {
		t.Errorf("the helper serves liveRoot as the volume's owner, got %v", hc.Env)
	}
	if c := sp.TaskTemplate.Placement.Constraints; len(c) != 1 || c[0] != "node.id==node-b" {
		t.Errorf("the helper goes where the service's task is, got %v", c)
	}
	if sp.Labels[mountVolumeLabel] != mountWorkloadVolume || sp.EndpointSpec.Mode != "dnsrr" {
		t.Errorf("the helper is the session's share, without a VIP, got %v %q", sp.Labels, sp.EndpointSpec.Mode)
	}
}
