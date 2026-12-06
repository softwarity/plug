package agent

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// The verb's argument gate: what reaches an orchestrator API, and what does
// not. A volume is a name or an absolute path; a name is not a shell word.
func TestVolumeArgShape(t *testing.T) {
	ok := []string{"data", "pg_data", "my-vol.v2", "/data", "/var/lib/postgresql/data", "A1"}
	for _, v := range ok {
		if !volumeArgOK(v) {
			t.Errorf("%q should be accepted", v)
		}
	}
	bad := []string{"", "-data", ".hidden", "/", "/a/../b", "a b", "/a b", "a;rm", "a/b",
		strings.Repeat("x", 64), "/" + strings.Repeat("x", 300)}
	for _, v := range bad {
		if volumeArgOK(v) {
			t.Errorf("%q should be refused", v)
		}
	}
}

// dispatch refuses a malformed mount-volume before any backend is asked. The
// answer is captured the way dispatch_test does: the verb runs in-process.
const hexPass = "0123456789abcdef0123456789abcdef01234567"

func TestMountVerbsValidateBeforeActing(t *testing.T) {
	try := func(cmd ...string) string { return refusalFor(t, cmd...) }
	for _, c := range [][]string{
		{"mount-volume"},
		{"mount-volume", "web"},
		{"mount-volume", "web", "data"},
		{"mount-volume", "web", "data", "40000"},
		{"mount-volume", "Web", "data", "40000", hexPass},
		{"mount-volume", "web", "a b", "40000", hexPass},
		{"mount-volume", "web", "data", "0", hexPass},
		{"mount-volume", "web", "data", "70000", hexPass},
		{"mount-volume", "web", "data", "x", hexPass},
		{"mount-volume", "web", "data", "40000", "short"},
		{"mount-volume", "web", "data", "40000", strings.Repeat("g", 40)},
		{"mount-volume", "web", "data", "40000", hexPass, "extra"},
		{"unmount-volume"},
		{"unmount-volume", "web", "data"},
		{"unmount-volume", "web", "data", "40000", "extra"},
		{"unmount-volume", "web", "/a/../b", "40000"},
		{"unmount-volume", "web", "data", "x"},
	} {
		if r := try(c...); !strings.HasPrefix(r, "error: ") {
			t.Errorf("%v: expected a refusal, got %q", c, r)
		}
	}
}

// Helper names are deterministic per (workload, volume, session), a valid
// container and DNS name, and distinct across volumes of one workload and
// across sessions on one volume.
func TestMountHelperName(t *testing.T) {
	a := mountHelperName("web", "data", "40001")
	if a != mountHelperName("web", "data", "40001") {
		t.Fatal("the helper name must be deterministic")
	}
	if a == mountHelperName("web", "/data", "40001") || a == mountHelperName("api", "data", "40001") || a == mountHelperName("web", "data", "40002") {
		t.Fatal("distinct (workload, volume, session) triples must not share a helper")
	}
	if !strings.HasPrefix(a, "plug-mnt-web-") || len(a) != len("plug-mnt-web-")+8 {
		t.Fatalf("unexpected shape %q", a)
	}
	if !nameRe.MatchString(a) {
		t.Fatalf("%q is not a DNS label", a)
	}
	// The workload's name is a label of up to 63 characters, and the helper's
	// name wraps it in a prefix and a hash: past 45 the whole no longer fits a
	// label, and every backend refused the helper (the k8s label value, the k8s
	// Service name, the Swarm service name). A name of 45 is the last one to
	// fit, and it keeps the shape every session knows.
	n45 := strings.Repeat("w", 45)
	if got := mountHelperName(n45, "data", "40001"); len(got) != 63 || !strings.HasPrefix(got, "plug-mnt-"+n45+"-") {
		t.Fatalf("a 45-char name fits as it always did, got %q (%d)", got, len(got))
	}
	for _, n := range []string{strings.Repeat("w", 46), strings.Repeat("w", 63), "a" + strings.Repeat("-b", 31)} {
		got := mountHelperName(n, "data", "40001")
		if len(got) > clusterNameMax || !nameRe.MatchString(got) {
			t.Fatalf("mountHelperName(%d chars) = %q: not a label the cluster takes", len(n), got)
		}
		if !strings.HasPrefix(got, "plug-mnt-") {
			t.Fatalf("the prefix is how a helper is told apart, got %q", got)
		}
		if got == mountHelperName(n, "logs", "40001") || got == mountHelperName(n, "data", "40002") {
			t.Fatalf("a cut name must still tell volumes and sessions apart: %q", got)
		}
		if got != mountHelperName(n, "data", "40001") {
			t.Fatal("a cut name must still be deterministic")
		}
	}
}

// The reply line is one token per field, so the client splits it on spaces;
// the password is the client's own and never comes back.
func TestMountReplyShape(t *testing.T) {
	if !passArgOK(hexPass) || passArgOK(strings.ToUpper(hexPass)) || passArgOK(hexPass[:31]) || passArgOK(strings.Repeat("a", 65)) {
		t.Fatal("passArgOK")
	}
	line := mountReply("10.0.0.7", hexPass)
	f := strings.Fields(line)
	if len(f) != 5 || f[0] != "mounted" {
		t.Fatalf("reply = %q", line)
	}
	want := map[string]string{"host": "10.0.0.7", "port": "445", "share": "vol", "user": mountUser(hexPass)}
	for _, kv := range f[1:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || want[k] != v {
			t.Errorf("field %q: want %s=%s", kv, k, want[k])
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("missing fields: %v", want)
	}
}

// What the developer asks for is resolved against what the container mounts:
// by path inside the container, or by volume name; a bind by its path; a
// tmpfs never. The refusal lists what was there.
func TestPickDockerMount(t *testing.T) {
	mounts := []dockerMount{
		{Type: "volume", Name: "pg_data", Source: "/var/lib/docker/volumes/pg_data/_data", Destination: "/var/lib/postgresql/data"},
		{Type: "bind", Source: "/srv/conf", Destination: "/etc/app"},
		{Type: "tmpfs", Destination: "/tmp"},
	}
	if m, _ := pickDockerMount("pg_data", mounts); m == nil || m.Name != "pg_data" {
		t.Fatal("by volume name")
	}
	if m, _ := pickDockerMount("/var/lib/postgresql/data", mounts); m == nil || m.Name != "pg_data" {
		t.Fatal("by container path")
	}
	if m, _ := pickDockerMount("/etc/app", mounts); m == nil || m.Type != "bind" || m.Source != "/srv/conf" {
		t.Fatal("a bind, by its path")
	}
	if m, _ := pickDockerMount("/tmp", mounts); m != nil {
		t.Fatal("a tmpfs has nothing to serve")
	}
	m, why := pickDockerMount("nope", mounts)
	if m != nil || !strings.Contains(why, "/var/lib/postgresql/data (volume pg_data)") || !strings.Contains(why, "/etc/app (bind /srv/conf)") || strings.Contains(why, "/tmp") {
		t.Fatalf("refusal should list the real mounts and not the tmpfs: %q", why)
	}
	if _, why := pickDockerMount("x", nil); why != "it mounts nothing" {
		t.Fatalf("no mounts: %q", why)
	}
	// The mount spec puts a volume by NAME and a bind by SOURCE at /mnt/vol.
	if s := mountSpec(&mounts[0]); s["Type"] != "volume" || s["Source"] != "pg_data" || s["Target"] != mountVolumePath {
		t.Fatalf("volume spec %v", s)
	}
	if s := mountSpec(&mounts[1]); s["Type"] != "bind" || s["Source"] != "/srv/conf" {
		t.Fatalf("bind spec %v", s)
	}
}

// A bind hands the helper a directory of the HOST, read-write and as root
// when root owns it: the host's root, its configuration, its device nodes and
// the daemon's own storage are refused, a project directory is not.
func TestBindSourceRefused(t *testing.T) {
	for _, src := range []string{
		"/", "/.", "//", "/etc", "/etc/", "/etc/nginx", "/var/run", "/var/run/docker.sock", "/run", "/run/secrets",
		"/proc", "/sys", "/dev", "/boot", "/root", "/root/.ssh", "/usr", "/usr/local/bin", "/bin", "/sbin",
		"/lib", "/lib64", "/var/lib/docker", "/var/lib/docker/volumes/x/_data",
		"/srv/../etc/nginx", // cleaned before it is compared
		"relative/path", "",
	} {
		if why := bindSourceRefused(src); why == "" {
			t.Errorf("%q must be refused", src)
		}
	}
	for _, src := range []string{
		"/srv/conf", "/home/dev/project", "/opt/app/data", "/data", "/var/lib/postgresql", "/var/www",
		"/mnt/data", "/tmp/build", "/etcetera", "/libraries", "/host_mnt/c/Users/dev/project", "/Users/dev/project",
	} {
		if why := bindSourceRefused(src); why != "" {
			t.Errorf("%q is a project directory and must be served, got %q", src, why)
		}
	}
	// mountRefused applies it to binds only: a named volume is the daemon's own.
	if why := mountRefused(&dockerMount{Type: "volume", Name: "etc", Source: "/var/lib/docker/volumes/etc/_data"}); why != "" {
		t.Errorf("a named volume is never refused, got %q", why)
	}
	if why := mountRefused(&dockerMount{Type: "bind", Source: "/etc", Destination: "/host-etc"}); why == "" || !strings.Contains(why, "/etc") {
		t.Errorf("a bind of /etc must be refused and named, got %q", why)
	}
	if why := mountRefused(&dockerMount{Type: "bind", Source: "/srv/conf", Destination: "/etc/app"}); why != "" {
		t.Errorf("the destination inside the container does not matter, got %q", why)
	}
}

// The Kubernetes half of the same resolution: a PVC by mount path or by claim
// name, and only PVC-backed mounts count (a configMap volume is files-of's).
func TestPickClaim(t *testing.T) {
	claim := func(n string) *struct {
		ClaimName string `json:"claimName"`
	} {
		return &struct {
			ClaimName string `json:"claimName"`
		}{ClaimName: n}
	}
	vols := []k8sVolume{
		{Name: "data", PVC: claim("geoserver-data")},
		{Name: "cfg"},
	}
	mounts := []k8sMount{
		{Name: "data", MountPath: "/opt/geoserver/data_dir"},
		{Name: "cfg", MountPath: "/etc/cfg"},
	}
	if c, _ := pickClaim("geoserver-data", vols, mounts); c != "geoserver-data" {
		t.Fatal("by claim name")
	}
	if c, _ := pickClaim("/opt/geoserver/data_dir", vols, mounts); c != "geoserver-data" {
		t.Fatal("by mount path")
	}
	if c, why := pickClaim("/etc/cfg", vols, mounts); c != "" || !strings.Contains(why, "/opt/geoserver/data_dir (pvc geoserver-data)") || strings.Contains(why, "/etc/cfg") {
		t.Fatalf("a configMap mount is not a claim: %q", why)
	}
	if _, why := pickClaim("x", nil, mounts); why != "it mounts no PersistentVolumeClaim" {
		t.Fatalf("no claims: %q", why)
	}
}

// ids is a helper identity read on the workload's process, for the tests.
func ids(uid, gid int) helperIDs { return helperIDs{uid: uid, gid: gid, hasUID: true, hasGID: true} }

// rawPod is a workload's pod as the API hands it back (decoded JSON: numbers
// are float64, lists []any), which is what workloadSpecOf reads.
func rawPod(t *testing.T, spec, status map[string]any) k8sPodObject {
	t.Helper()
	return roundTrip(map[string]any{"metadata": map[string]any{"name": "web-0"}, "spec": spec, "status": status})
}

// cloneOf is the workloadSpec of a one-container workload whose container
// securityContext is csc and whose pod's is psc (nil for none).
func cloneOf(t *testing.T, psc, csc map[string]any) workloadSpec {
	t.Helper()
	c := map[string]any{"name": "web", "image": "example/web:1"}
	if csc != nil {
		c["securityContext"] = csc
	}
	spec := map[string]any{"containers": []any{c}}
	if psc != nil {
		spec["securityContext"] = psc
	}
	return workloadSpecOf(rawPod(t, spec, nil), "web")
}

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// The helper pod is the workload's clone: its image, pinned to the digest its
// pod runs, pulled the way it is, with its pull secrets; the agent binary
// brought by an init container of the agent's image into /.plug, which the
// server runs from; the claim at /mnt/vol, the credential in the environment;
// pinned to the workload's node with the taints it tolerates there; the
// session owner in an ANNOTATION (a label value cannot carry host:port) and a
// label-safe volume value (a path cannot be a label value either).
func TestK8sMountPodShape(t *testing.T) {
	raw := rawPod(t, map[string]any{
		"nodeName":         "node-2",
		"imagePullSecrets": []any{map[string]any{"name": "regcred"}},
		"tolerations":      []any{map[string]any{"key": "dedicated", "operator": "Exists", "effect": "NoExecute"}},
		"securityContext": map[string]any{"runAsNonRoot": true, "fsGroup": 2000, "fsGroupChangePolicy": "OnRootMismatch",
			"supplementalGroups": []any{3000}, "seLinuxOptions": map[string]any{"level": "s0:c1,c2"}},
		"containers": []any{map[string]any{
			"name": "web", "image": "registry.example:5000/shop/web:2.1", "imagePullPolicy": "Always",
			"securityContext": map[string]any{"runAsUser": 1000680000, "runAsGroup": 0, "allowPrivilegeEscalation": true,
				"capabilities": map[string]any{"add": []any{"NET_ADMIN"}}},
		}},
	}, map[string]any{"containerStatuses": []any{map[string]any{
		"name": "web", "imageID": "registry.example:5000/shop/web@" + testDigest,
	}}})
	w := workloadSpecOf(raw, "web")
	pod := roundTrip(k8sMountPod("shop", "plug-mnt-web-abcd1234", "web", "/data", "web-data",
		"softwarity/plug:2.20.0", "10.1.2.3:40001", "s3cret", []string{"10.1.2.3"}, w))
	meta := anyMap(pod["metadata"])
	labels, ann := anyMap(meta["labels"]), anyMap(meta["annotations"])
	if labels[mountLabel] != "1" || labels[mountOfLabel] != "web" || labels["app"] != "plug-mount" || labels[mountHelperLabel] != "plug-mnt-web-abcd1234" {
		t.Fatalf("labels %v", labels)
	}
	if strings.Contains(labels[mountVolumeLabel].(string), "/") || ann[mountVolumeLabel] != "/data" {
		t.Fatalf("volume: label %q, annotation %q", labels[mountVolumeLabel], ann[mountVolumeLabel])
	}
	if ann[sessionOwnerLabel] != "10.1.2.3:40001" || ann[carriesSpecAnn] != "web" {
		t.Fatalf("annotations %v", ann)
	}
	spec := anyMap(pod["spec"])
	if spec["nodeName"] != "node-2" || spec["automountServiceAccountToken"] != false {
		t.Fatalf("nodeName %v, automount %v", spec["nodeName"], spec["automountServiceAccountToken"])
	}
	if !reflect.DeepEqual(spec["imagePullSecrets"], []any{map[string]any{"name": "regcred"}}) || len(anySlice(spec["tolerations"])) != 1 {
		t.Fatalf("pull secrets %v, tolerations %v", spec["imagePullSecrets"], spec["tolerations"])
	}
	vols := anySlice(spec["volumes"])
	if len(vols) != 2 || anyMap(anyMap(vols[0])["persistentVolumeClaim"])["claimName"] != "web-data" ||
		anyMap(vols[1])["name"] != plugBinVolume || anyMap(vols[1])["emptyDir"] == nil {
		t.Fatalf("volumes %v: the claim, and the emptyDir the binary arrives in", vols)
	}
	c := anyMap(anySlice(spec["containers"])[0])
	if c["image"] != "registry.example:5000/shop/web@"+testDigest || c["imagePullPolicy"] != "Always" {
		t.Fatalf("image %v (%v): the workload's, pinned to what its pod runs", c["image"], c["imagePullPolicy"])
	}
	if helperBinary != "/.plug/plug-agent" || !reflect.DeepEqual(anyStrings(c["command"]), []string{helperBinary, "mount-serve"}) {
		t.Fatalf("command %v", c["command"])
	}
	var mounts []string
	for _, m := range anySlice(c["volumeMounts"]) {
		mounts = append(mounts, anyMap(m)["name"].(string)+"@"+anyMap(m)["mountPath"].(string))
	}
	if !reflect.DeepEqual(mounts, []string{"vol@" + mountVolumePath, plugBinVolume + "@" + plugBinDir}) {
		t.Fatalf("volumeMounts %v", mounts)
	}
	env := map[string]string{}
	for _, e := range anySlice(c["env"]) {
		env[anyMap(e)["name"].(string)] = anyMap(e)["value"].(string)
	}
	if env[smbUserEnv] != mountUser("s3cret") || env[smbPassEnv] != "s3cret" || env[smbShareEnv] != mountShare || env[smbAllowEnv] != "10.1.2.3" {
		t.Fatalf("env %v", env)
	}
	// On Kubernetes the password stays in the environment: a Secret would
	// need a verb the manifest's RBAC does not grant. The refusal is noted
	// where the binary is, the workload's image may have no /tmp. Nobody
	// guessed the uid, so the log is told of no fallback.
	if _, viaFile := env[smbPassFileEnv]; viaFile {
		t.Fatal("the k8s helper must not be pointed at a password file nothing mounts")
	}
	if env[smbRefusedEnv] != plugBinDir+"/mount-refused" {
		t.Fatalf("refusal file %q", env[smbRefusedEnv])
	}
	if _, told := env[smbNoteEnv]; told {
		t.Fatalf("a clone runs as the workload by construction, no note: %v", env)
	}
	if ports := anySlice(c["ports"]); len(ports) != 1 || anyMap(ports[0])["containerPort"] != float64(1445) {
		t.Fatalf("ports %v", ports)
	}
	// The workload's identity, and nothing else of its securityContext: the
	// pod's user fields (not its SELinux level), the container's uid and
	// gid, under the plug pod's own hardening (no escalation, no capability,
	// the runtime's seccomp profile), which the workload's own escalation
	// and capability do not loosen.
	if psc := anyMap(spec["securityContext"]); !reflect.DeepEqual(psc, map[string]any{"runAsNonRoot": true, "fsGroup": float64(2000),
		"fsGroupChangePolicy": "OnRootMismatch", "supplementalGroups": []any{float64(3000)}}) {
		t.Fatalf("pod securityContext %v", psc)
	}
	sc := anyMap(c["securityContext"])
	if len(sc) != 5 || sc["runAsUser"] != float64(1000680000) || sc["runAsGroup"] != float64(0) || sc["allowPrivilegeEscalation"] != false ||
		anyMap(sc["seccompProfile"])["type"] != "RuntimeDefault" {
		t.Fatalf("container securityContext %v", sc)
	}
	if caps := anyMap(sc["capabilities"]); len(caps) != 1 || !reflect.DeepEqual(caps["drop"], []any{"ALL"}) {
		t.Fatalf("every capability dropped and none added, got %v", caps)
	}
	// The init containers: the agent's image, copying itself into /.plug as
	// the workload's uid, hardened the same way; then the workload's image
	// writing down its ENV, as the workload's user, with none of the spec's
	// variables.
	inits := anySlice(spec["initContainers"])
	if len(inits) != 2 {
		t.Fatalf("initContainers %v", inits)
	}
	if ie := anyMap(inits[1]); ie["image"] != c["image"] || ie["env"] != nil || ie["envFrom"] != nil ||
		!reflect.DeepEqual(anyStrings(ie["command"]), []string{helperBinary, "env-dump", imageEnvFile}) ||
		anyMap(ie["securityContext"])["runAsUser"] != float64(1000680000) {
		t.Fatalf("image-env init container %v", ie)
	}
	ic := anyMap(inits[0])
	if ic["image"] != "softwarity/plug:2.20.0" || !reflect.DeepEqual(anyStrings(ic["command"]), []string{agentBinary, "copy-self", helperBinary}) {
		t.Fatalf("init container %v", ic)
	}
	if m := anyMap(anySlice(ic["volumeMounts"])[0]); m["name"] != plugBinVolume || m["mountPath"] != plugBinDir {
		t.Fatalf("init container mounts %v", ic["volumeMounts"])
	}
	isc := anyMap(ic["securityContext"])
	if isc["runAsUser"] != float64(1000680000) || isc["runAsNonRoot"] != true || isc["allowPrivilegeEscalation"] != false ||
		!reflect.DeepEqual(anyMap(isc["capabilities"]), map[string]any{"drop": []any{"ALL"}}) || anyMap(isc["seccompProfile"])["type"] != "RuntimeDefault" {
		t.Fatalf("init container securityContext %v", isc)
	}
	if labelSafe("web-data") != "web-data" || !strings.HasPrefix(labelSafe("/a/b"), "path-") {
		t.Fatal("labelSafe")
	}
	// Everything the sweep and the Service rely on is the same whoever it runs as.
	other := roundTrip(k8sMountPod("shop", "plug-mnt-web-abcd1234", "web", "/data", "web-data",
		"softwarity/plug:2.20.0", "10.1.2.3:40001", "s3cret", []string{"10.1.2.3"}, cloneOf(t, nil, nil)))
	if !reflect.DeepEqual(labels, anyMap(anyMap(other["metadata"])["labels"])) {
		t.Fatal("labels must not depend on the workload's identity")
	}
}

// Who the clone runs as, and the capabilities it keeps, from what the
// workload's spec says. A non-root uid or runAsNonRoot: the workload's user,
// no capability, the init container non-root too (a restricted admission
// asks it of every container), as the workload's uid or, when only the
// image's USER names it, as nonroot. Root, or nothing said (the image's USER
// stands, and may be root): SETUID and SETGID kept, for a root mount-serve to
// become the volume's owner (an image whose entrypoint would drop to its
// user), and the init container as the pod says. Would have caught: a
// runAsNonRoot invented on a pod whose image is root (never starts), a
// restricted pod refused for a capability, an init container a restricted
// admission refuses.
func TestK8sMountPodIdentityFollowsTheWorkload(t *testing.T) {
	type sc = map[string]any
	for _, tc := range []struct {
		name               string
		psc, csc           sc
		wantAdd            bool
		wantInitUID        any // nil: none said on the init container
		wantPodSC, wantCSC sc
	}{
		{name: "nothing said", wantAdd: true},
		{name: "root said", psc: sc{"runAsUser": 0}, wantAdd: true, wantPodSC: sc{"runAsUser": float64(0)}},
		{name: "the image's non-root USER", psc: sc{"runAsNonRoot": true}, wantInitUID: float64(initNonRootUID),
			wantPodSC: sc{"runAsNonRoot": true}},
		{name: "a uid on the container", csc: sc{"runAsUser": 1001}, wantInitUID: float64(1001), wantCSC: sc{"runAsUser": float64(1001)}},
		{name: "the container's word over the pod's", psc: sc{"runAsUser": 1002, "runAsNonRoot": true}, csc: sc{"runAsUser": 0, "runAsNonRoot": false},
			wantAdd: true, wantPodSC: sc{"runAsUser": float64(1002), "runAsNonRoot": true}, wantCSC: sc{"runAsUser": float64(0), "runAsNonRoot": false}},
	} {
		pod := roundTrip(k8sMountPod("shop", "h", "web", "data", "c", "img", "o", "p", nil, cloneOf(t, tc.psc, tc.csc)))
		spec := anyMap(pod["spec"])
		if got := anyMap(spec["securityContext"]); !reflect.DeepEqual(got, map[string]any(tc.wantPodSC)) && (len(got) != 0 || len(tc.wantPodSC) != 0) {
			t.Errorf("%s: pod securityContext %v, want %v", tc.name, got, tc.wantPodSC)
		}
		csc := anyMap(anyMap(anySlice(spec["containers"])[0])["securityContext"])
		for k, v := range tc.wantCSC {
			if csc[k] != v {
				t.Errorf("%s: container %s = %v, want %v", tc.name, k, csc[k], v)
			}
		}
		caps := anyMap(csc["capabilities"])
		if _, added := caps["add"]; added != tc.wantAdd || !reflect.DeepEqual(caps["drop"], []any{"ALL"}) {
			t.Errorf("%s: capabilities %v, added want %v", tc.name, caps, tc.wantAdd)
		}
		if tc.wantAdd && !reflect.DeepEqual(caps["add"], []any{"SETUID", "SETGID"}) {
			t.Errorf("%s: a clone that may be root keeps what it needs to become the owner and nothing else: %v", tc.name, caps)
		}
		isc := anyMap(anyMap(anySlice(spec["initContainers"])[0])["securityContext"])
		if isc["runAsUser"] != tc.wantInitUID || (tc.wantInitUID != nil) != (isc["runAsNonRoot"] == true) {
			t.Errorf("%s: init container securityContext %v, want uid %v", tc.name, isc, tc.wantInitUID)
		}
	}
}

// The image a clone runs: the workload's, pinned to the digest its pod runs
// when the runtime reports one for the same repository, whatever the
// spelling; the spec as written otherwise.
func TestWorkloadImagePinsToWhatThePodRuns(t *testing.T) {
	other := "sha256:" + strings.Repeat("f", 64)
	for _, tc := range []struct{ spec, id, want string }{
		{"hashicorp/http-echo:1.0.0", "docker.io/hashicorp/http-echo@" + testDigest, "hashicorp/http-echo@" + testDigest},
		{"nginx", "docker.io/library/nginx@" + testDigest, "nginx@" + testDigest},
		{"nginx:1.27", "docker-pullable://nginx@" + testDigest, "nginx@" + testDigest},
		{"index.docker.io/library/nginx:1.27", "docker.io/library/nginx@" + testDigest, "index.docker.io/library/nginx@" + testDigest},
		{"registry.example:5000/a/b:1", "registry.example:5000/a/b@" + testDigest, "registry.example:5000/a/b@" + testDigest},
		{"registry.example:5000/a/b", "registry.example:5000/a/b@" + testDigest, "registry.example:5000/a/b@" + testDigest},
		{"localhost/app:dev", "localhost/app@" + testDigest, "localhost/app@" + testDigest},
		// Another repository, a locally loaded image, a digest already, nothing reported, a digest cut short.
		{"mirror.example/b:1", "docker.io/library/b@" + testDigest, "mirror.example/b:1"},
		{"app:dev", testDigest, "app:dev"},
		{"app@" + other, "docker.io/library/app@" + testDigest, "app@" + other},
		{"app:1", "", "app:1"},
		{"app:1", "docker.io/library/app@sha256:abc", "app:1"},
	} {
		if got := workloadImage(tc.spec, tc.id); got != tc.want {
			t.Errorf("workloadImage(%q, %q) = %q, want %q", tc.spec, tc.id, got, tc.want)
		}
	}
}

// The workload's ids, off its process: the REAL uid and gid, first value of
// the two lines; both or nothing, and nothing from a line that is not numbers.
func TestParseProcStatusIDs(t *testing.T) {
	status := "Name:\tpostgres\nUmask:\t0077\nState:\tS (sleeping)\nPid:\t1\nUid:\t999\t1000\t1000\t1000\nGid:\t998\t0\t0\t0\nFDSize:\t64\nGroups:\t998\n"
	if uid, gid, ok := parseProcStatusIDs(status); !ok || uid != 999 || gid != 998 {
		t.Fatalf("got %d:%d %v, want the real ids 999:998", uid, gid, ok)
	}
	if uid, gid, ok := parseProcStatusIDs("Uid:\t0\t0\t0\t0\nGid:\t0\t0\t0\t0\n"); !ok || uid != 0 || gid != 0 {
		t.Fatalf("root is an answer: %d:%d %v", uid, gid, ok)
	}
	if uid, gid, ok := parseProcStatusIDs("Uid:\t1000680000\t1000680000\t1000680000\t1000680000\nGid:\t0\t0\t0\t0\n"); !ok || uid != 1000680000 || gid != 0 {
		t.Fatalf("an OpenShift uid: %d:%d %v", uid, gid, ok)
	}
	for name, bad := range map[string]string{
		"empty":            "",
		"no Gid line":      "Name:\tx\nUid:\t1000\t1000\t1000\t1000\n",
		"no Uid line":      "Gid:\t1000\t1000\t1000\t1000\n",
		"neither":          "Name:\tx\nPid:\t1\n",
		"uid not a number": "Uid:\tabc\t0\t0\t0\nGid:\t1000\t0\t0\t0\n",
		"gid not a number": "Uid:\t1000\t0\t0\t0\nGid:\t-\t0\t0\t0\n",
		"negative":         "Uid:\t-1\t0\t0\t0\nGid:\t1000\t0\t0\t0\n",
		"no value":         "Uid:\nGid:\n",
		"not a status":     "cat: can't open '/proc/1/status': Permission denied\n",
	} {
		if uid, gid, ok := parseProcStatusIDs(bad); ok {
			t.Errorf("%s: got %d:%d, want nothing", name, uid, gid)
		}
	}
}

// The fallbacks, in order: the process when it answered, else the declared
// user when it is numeric, else nothing; and the forms Docker's User takes.
func TestWorkloadIDsFallBackToTheDeclaredUser(t *testing.T) {
	status := "Uid:\t999\t999\t999\t999\nGid:\t998\t998\t998\t998\n"
	if got, read := workloadIDs(status, declaredIDs("1000:1000")); !read || got != ids(999, 998) || got.user() != "999:998" || got.note(read) != "" {
		t.Fatalf("the process wins over the spec: %+v %v", got, read)
	}
	if got, read := workloadIDs("", declaredIDs("1000:1001")); read || got != ids(1000, 1001) || got.user() != "1000:1001" || !strings.Contains(got.note(read), "declares") {
		t.Fatalf("no exec: the declared user, said: %+v %v", got, read)
	}
	if got, _ := workloadIDs("", declaredIDs(" 1000 ")); got.user() != "1000" || got.hasGID {
		t.Fatalf("a uid alone stays a uid alone: %+v", got)
	}
	if got, _ := workloadIDs("", declaredIDs("1000:staff")); got.user() != "1000" {
		t.Fatalf("a named group says nothing here: %+v", got)
	}
	for _, named := range []string{"", "postgres", "postgres:postgres", "postgres:999", "-1", ":1000"} {
		got, read := workloadIDs("", declaredIDs(named))
		if got.hasUID || got.user() != "" || !strings.Contains(got.note(read), "image's user") {
			t.Errorf("%q is no numeric uid, got %+v", named, got)
		}
	}
}

// What the agent dials for a destination: a mount helper announced on 445 is
// reached on the port it listens on, and nothing else is touched. Would have
// caught: a workload's own 445 rewritten, a helper's other port rewritten, a
// helper dialled on 445 where nothing listens.
func TestMountDialPort(t *testing.T) {
	helper := mountHelperName("db", "pgdata", "41020")
	if got := mountDialPort(helper, "445"); got != "1445" {
		t.Fatalf("a helper's announced port is dialled on its listen port, got %s", got)
	}
	if got := mountDialPort(mountHelperName(strings.Repeat("w", 63), "data", "40001"), "445"); got != "1445" {
		t.Fatalf("a helper whose name was cut to fit is still a helper, got %s", got)
	}
	for _, c := range [][2]string{
		{helper, "1445"}, {helper, "80"}, {"db", "445"}, {"files.shop.svc", "445"}, {"10.0.1.7", "445"},
		{"plug-sp-db", "445"}, {"my-plug-mnt-db-abcd1234", "445"}, {"", "445"},
	} {
		if got := mountDialPort(c[0], c[1]); got != c[1] {
			t.Errorf("%s:%s is not a helper's announced port, got %s", c[0], c[1], got)
		}
	}
	if mountHelperPort != "445" || smbListenPort != 1445 {
		t.Fatal("445 announced, 1445 listened on")
	}
}

// Who the server runs as. A process that is not root is what the agent made it, the
// workload's ids, and stays that. A root process is the fallback (the agent
// could not tell): the owner of the volume's root decides, and the process changes
// identity for it; a root-owned volume, or one that cannot be read, is served
// as root with nothing to change. Would have caught: a helper started as the
// workload's uid trying to become the volume's owner, files written as root
// on a volume that is someone's.
func TestServeIdentity(t *testing.T) {
	owner := func(uid, gid int, err error) func() (int, int, error) {
		return func() (int, int, error) { return uid, gid, err }
	}
	unasked := func() (int, int, error) {
		t.Error("a process that is not root does not ask who owns the volume")
		return 0, 0, nil
	}
	if uid, gid, from, change := serveIdentity(1000680000, 0, unasked); uid != 1000680000 || gid != 0 || change || !strings.Contains(from, "the workload's, given by the agent") {
		t.Errorf("not root: %d:%d %q %v", uid, gid, from, change)
	}
	if uid, gid, from, change := serveIdentity(0, 0, owner(1000, 1001, nil)); uid != 1000 || gid != 1001 || !change || !strings.Contains(from, "the volume owner's") {
		t.Errorf("root, a volume that is someone's: %d:%d %q %v", uid, gid, from, change)
	}
	if uid, gid, from, change := serveIdentity(0, 0, owner(0, 0, nil)); uid != 0 || gid != 0 || change || !strings.Contains(from, "the volume owner's") {
		t.Errorf("root, a root-owned volume: %d:%d %q %v", uid, gid, from, change)
	}
	if uid, gid, _, change := serveIdentity(0, 0, owner(0, 0, os.ErrPermission)); uid != 0 || gid != 0 || change {
		t.Errorf("root, an owner that cannot be read: %d:%d %v", uid, gid, change)
	}
}

// The owner of a directory, asked of the kernel: this process's own ids for a
// directory it just made.
func TestOwnerIDs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mount-serve runs in the Linux image only")
	}
	uid, gid, err := ownerIDs(t.TempDir())
	if err != nil || uid != os.Getuid() {
		t.Fatalf("owner %d:%d %v, want uid %d", uid, gid, err, os.Getuid())
	}
	if _, _, err := ownerIDs(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("a missing path has no owner")
	}
}

// The password reaches the helper by one of two routes: the environment
// (Docker, Kubernetes) or a file the orchestrator mounts (a Swarm secret),
// trimmed of the newline a secret made with echo carries.
func TestSmbPassword(t *testing.T) {
	if p, from, err := smbPassword("abc", ""); p != "abc" || err != nil || !strings.Contains(from, "environment") {
		t.Fatalf("env: %q %q %v", p, from, err)
	}
	f := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(f, []byte("fromfile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, from, err := smbPassword("", f); p != "fromfile" || err != nil || !strings.Contains(from, f) {
		t.Fatalf("file: %q %q %v", p, from, err)
	}
	// The environment wins when both are set: it is what the agent meant.
	if p, _, _ := smbPassword("env", f); p != "env" {
		t.Fatalf("both: %q", p)
	}
	if p, _, err := smbPassword("", ""); p != "" || err != nil {
		t.Fatalf("neither: %q %v", p, err)
	}
	if _, _, err := smbPassword("", filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("a missing password file is an error, not an empty password")
	}
}

// mountEnv, the agent's side of the same contract: the password in the
// environment OR the file's path, never both; the allow list always, empty
// when unknown; the note only when there is one.
func TestMountEnv(t *testing.T) {
	has := func(env []string, kv string) bool {
		for _, e := range env {
			if e == kv {
				return true
			}
		}
		return false
	}
	env := mountEnv(mountUser("s3cret"), "s3cret", "", []string{"10.0.1.5", "10.0.2.5"}, "")
	if !has(env, smbPassEnv+"=s3cret") || !has(env, smbAllowEnv+"=10.0.1.5 10.0.2.5") || !has(env, smbUserEnv+"="+mountUser("s3cret")) || !has(env, smbShareEnv+"="+mountShare) {
		t.Fatalf("env %v", env)
	}
	for _, e := range env {
		if strings.HasPrefix(e, smbPassFileEnv+"=") || strings.HasPrefix(e, smbNoteEnv+"=") {
			t.Fatalf("unasked variable in %v", env)
		}
	}
	viaFile := mountEnv("plug-0", "", "/run/secrets/plug-mnt-web-abcd1234", nil, "fell back")
	if !has(viaFile, smbPassFileEnv+"=/run/secrets/plug-mnt-web-abcd1234") || !has(viaFile, smbAllowEnv+"=") || !has(viaFile, smbNoteEnv+"=fell back") {
		t.Fatalf("env %v", viaFile)
	}
	for _, e := range viaFile {
		if strings.HasPrefix(e, smbPassEnv+"=") {
			t.Fatalf("the password must not ride the environment beside its file: %v", viaFile)
		}
	}
}

// mountAllow is built from this process's interfaces plus what the
// orchestrator adds; loopback never counts, a duplicate counts once, an
// operator's "any" clears it all, and an operator's subnet rides along.
func TestMountAllow(t *testing.T) {
	t.Setenv(mountAllowEnv, "")
	got := mountAllow("10.9.9.9", "127.0.0.1", "10.9.9.9", "", "fe80::1")
	seen := map[string]bool{}
	for _, a := range got {
		if seen[a] {
			t.Fatalf("duplicate %s in %v", a, got)
		}
		seen[a] = true
		if ip := net.ParseIP(a); ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			t.Fatalf("%s has no place in an allow list: %v", a, got)
		}
	}
	if !seen["10.9.9.9"] {
		t.Fatalf("the orchestrator's address is missing from %v", got)
	}
	if !sort.StringsAreSorted(got) {
		t.Fatalf("not deterministic: %v", got)
	}
	t.Setenv(mountAllowEnv, "10.244.0.0/16 any")
	if got := mountAllow("10.9.9.9"); got != nil {
		t.Fatalf("\"any\" must clear the filter, got %v", got)
	}
	t.Setenv(mountAllowEnv, "10.244.0.0/16")
	got = mountAllow("10.9.9.9")
	found := false
	for _, a := range got {
		found = found || a == "10.244.0.0/16"
	}
	if !found {
		t.Fatalf("the operator's subnet is missing from %v", got)
	}
}

// The helper joins ONE network, the same one at every re-provision whatever
// order the daemon listed them in.
func TestMountNetwork(t *testing.T) {
	if mountNetwork([]string{"shop_default", "shop_backend"}) != "shop_backend" || mountNetwork([]string{"shop_backend", "shop_default"}) != "shop_backend" {
		t.Fatal("the choice must not depend on the order")
	}
	if mountNetwork([]string{"only"}) != "only" {
		t.Fatal("one network is that network")
	}
}

// The image the helper runs is the agent's own unless an embedder overrides
// it - the same rule as the signpost.
func TestMountImage(t *testing.T) {
	t.Setenv(mountImageEnv, "")
	if mountImage("softwarity/plug:2.20.0") != "softwarity/plug:2.20.0" {
		t.Fatal("default is the agent's image")
	}
	t.Setenv(mountImageEnv, "  gateway/plug:mount  ")
	if mountImage("softwarity/plug:2.20.0") != "gateway/plug:mount" {
		t.Fatal("the override wins, trimmed")
	}
}

// volumes-of: what a workload mounts as DATA, in one line - never a tmpfs,
// never the secrets mount (files-of's), sorted; and the empty answer.
func TestDataVolumePathsAndReply(t *testing.T) {
	mounts := []dockerMount{
		{Type: "volume", Name: "pg", Destination: "/var/lib/postgresql/data"},
		{Type: "bind", Source: "/srv/x", Destination: "/data"},
		{Type: "tmpfs", Destination: "/tmp"},
		{Type: "bind", Source: "/run/secrets/x", Destination: "/run/secrets"},
		{Type: "bind", Source: "/x", Destination: "/run/secrets/tkofile"},
		{Type: "bind", Source: "/y", Destination: "/with space"},
		{Type: "bind", Source: "/etc", Destination: "/host-etc"}, // the helper would refuse it
	}
	got := dataVolumePaths(mounts)
	if strings.Join(got, ",") != "/data,/var/lib/postgresql/data" {
		t.Fatalf("paths = %v", got)
	}
	if volumesReply(got) != "volumes /data /var/lib/postgresql/data" || volumesReply(nil) != "volumes" {
		t.Fatalf("reply = %q / %q", volumesReply(got), volumesReply(nil))
	}
	if answered := refusalFor(t, "volumes-of", "Bad Name"); !strings.HasPrefix(answered, "error: ") {
		t.Fatalf("a bad name must be refused: %q", answered)
	}
}

// The Service in front of a Kubernetes helper: plug's own (the Service sweep
// reaps it with a dead session's names), a mount's, selecting the one pod by
// the helper label the pod carries; 445 for the client, the port the server listens
// on behind it.
func TestK8sMountServiceShape(t *testing.T) {
	svc := k8sMountService("shop", "plug-mnt-web-abcd1234", "10.1.2.3:40001")
	meta := svc["metadata"].(map[string]any)
	labels := meta["labels"].(map[string]string)
	if labels[k8sManaged] != "plug" || labels[mountLabel] != "1" {
		t.Fatalf("labels %v", labels)
	}
	if meta["annotations"].(map[string]string)[sessionOwnerLabel] != "10.1.2.3:40001" {
		t.Fatal("the owner annotation")
	}
	spec := svc["spec"].(map[string]any)
	if spec["selector"].(map[string]string)[mountHelperLabel] != "plug-mnt-web-abcd1234" {
		t.Fatalf("selector %v", spec["selector"])
	}
	pod := k8sMountPod("shop", "plug-mnt-web-abcd1234", "web", "/data", "c", "img", "o", "p", nil, cloneOf(t, nil, nil))
	if pod["metadata"].(map[string]any)["labels"].(map[string]string)[mountHelperLabel] != "plug-mnt-web-abcd1234" {
		t.Fatal("the pod must carry the label the Service selects")
	}
	port := spec["ports"].([]map[string]any)[0]
	if port["port"] != 445 || port["targetPort"] != 1445 ||
		anyMap(anySlice(anyMap(roundTrip(pod)["spec"])["containers"])[0])["ports"].([]any)[0].(map[string]any)["containerPort"] != float64(1445) {
		t.Fatalf("the Service answers 445 and targets the port the container listens on, got %v", port)
	}
}

// mount-status: one line, the orchestrator's words after the state.
func TestMountStatusLine(t *testing.T) {
	if statusLine("running", "") != "status running" || statusLine("pending", "no suitable node") != "status pending: no suitable node" {
		t.Fatal("statusLine")
	}
	for _, c := range [][]string{{"mount-status"}, {"mount-status", "web", "data"}, {"mount-status", "Web", "data", "40000"}, {"mount-status", "web", "data", "x"}} {
		if answered := refusalFor(t, c...); !strings.HasPrefix(answered, "error: ") {
			t.Errorf("%v: expected a refusal, got %q", c, answered)
		}
	}
}

// The built-in server's source filter: an address becomes its own subnet, a
// subnet is kept, and an entry that does not parse refuses the start instead
// of shrinking the list towards "anyone".
func TestAllowPrefixes(t *testing.T) {
	got, err := allowPrefixes([]string{"10.0.1.5", "10.42.0.0/16", "fd00::7"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.1.5/32", "10.42.0.0/16", "fd00::7/128"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i, p := range got {
		if p.String() != want[i] {
			t.Errorf("entry %d: got %s, want %s", i, p, want[i])
		}
	}
	if _, err := allowPrefixes([]string{"10.0.1.5", "not-an-address"}); err == nil {
		t.Error("an entry that does not parse must be refused")
	}
	if got, err := allowPrefixes(nil); err != nil || len(got) != 0 {
		t.Errorf("no entry: got %v, %v", got, err)
	}
}

// Where the agent dials a helper. On Kubernetes, the pod's own address on the
// port the server listens on, never the Service: a kube-proxy that
// masquerades Service traffic shows the helper the node's address, which its
// filter refuses. Would have caught: a mount that works on a cluster whose
// pod CIDR kube-proxy knows and times out on one where it does not.
func TestMountDialAddrGoesToTheHelperPodOnKubernetes(t *testing.T) {
	helper := mountHelperName("db", "pgdata", "41020")
	if got := mountDialAddr(helper, "445"); got != helper+":1445" {
		t.Errorf("no orchestrator in front: got %s, want the listen port of the name", got)
	}
	fa := newFakeAPIServer(t, "ns", "10.0.0.5")
	if got := mountDialAddr(helper, "445"); got != helper+":445" {
		t.Errorf("a helper pod that cannot be read: got %s, want its Service, as before", got)
	}
	fa.add("pods", map[string]any{"metadata": map[string]any{"name": helper},
		"status": map[string]any{"phase": "Running", "podIP": "10.244.7.9"}})
	if got := mountDialAddr(helper, "445"); got != "10.244.7.9:1445" {
		t.Errorf("got %s, want the helper pod's address on its listen port", got)
	}
	for _, c := range [][2]string{{"db", "445"}, {helper, "80"}, {"files.shop.svc", "445"}} {
		if got := mountDialAddr(c[0], c[1]); got != c[0]+":"+c[1] {
			t.Errorf("%s:%s is no helper's announced port, got %s", c[0], c[1], got)
		}
	}
}

// A refused source travels from the helper's server to mount-status: noted
// in the helper's file, printed by the mode the agent execs, worded by the
// agent. Would have caught: the refusal living only in the log of a pod
// that is gone by the time anyone looks.
func TestARefusedSourceReachesMountStatus(t *testing.T) {
	mountRefusedFile = filepath.Join(t.TempDir(), "refused")
	t.Cleanup(func() { mountRefusedFile = "/tmp/plug-mount-refused" })
	noteRefusal("served %s", []any{"x"})
	if _, err := os.Stat(mountRefusedFile); err == nil {
		t.Fatal("a line that is no refusal was noted")
	}
	noteRefusal("refused connection from %v: source not allowed", []any{&net.TCPAddr{IP: net.ParseIP("10.1.0.8"), Port: 62689}})
	if b, _ := os.ReadFile(mountRefusedFile); string(b) != "10.1.0.8\n" {
		t.Fatalf("noted %q, want the source address alone", b)
	}

	helper := mountHelperName("db", "pgdata", "41020")
	fa := newFakeAPIServer(t, "ns", "10.0.0.5")
	fa.add("pods", map[string]any{"metadata": map[string]any{"name": helper},
		"status": map[string]any{"phase": "Running", "podIP": "10.244.7.9"}})
	if got := mountStatus(helper); got != "status running" {
		t.Errorf("a helper that refused nothing: %q", got)
	}
	fa.execAnswers(helperBinary+" mount-refused", "10.1.0.8 10.0.0.5\n")
	if got, want := mountStatus(helper), "status refused: 10.1.0.8, while only 10.0.0.5 may connect"; got != want {
		t.Errorf("mount-status = %q, want %q", got, want)
	}
}

// An agent embedded in a gateway has no Deployment of plug's to read its image
// off: the plug pods take plug's binary from the image published for its
// release, the flavour dropped. A build that is no release has none.
func TestReleaseTag(t *testing.T) {
	for v, want := range map[string]string{
		"2.34.0":         "2.34.0",
		"2.34.0-hosted":  "2.34.0",
		"10.1.12":        "10.1.12",
		"dev+9f2a1c":     "",
		"2.34":           "",
		"2.34.0-rc1":     "",
		"unknown":        "",
		"2.34.0-hosted ": "",
	} {
		if got := releaseTag(v); got != want {
			t.Errorf("releaseTag(%q) = %q, want %q", v, got, want)
		}
	}
}

// The embedder's image wins over anything the agent would read, and no API is
// asked for it.
func TestK8sHelperImageEmbedderFirst(t *testing.T) {
	t.Setenv(mountImageEnv, "mirror.local/plug:2.34.0")
	if got, err := k8sHelperImage(); err != nil || got != "mirror.local/plug:2.34.0" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// Each mount has an SMB user of its own, drawn from its password: macOS keeps
// one session per server and user, and every mount is reached at 127.0.0.1.
func TestMountUserIsPerMount(t *testing.T) {
	a, b := mountUser(hexPass), mountUser(strings.Repeat("a", 40))
	if a == b || !strings.HasPrefix(a, "plug-") || len(a) != len("plug-")+8 || strings.ContainsAny(a, " =") {
		t.Fatalf("users %q and %q, want distinct plug-<8 hex> tokens", a, b)
	}
	if mountUser(hexPass) != a {
		t.Fatal("the user of one password changed between two calls")
	}
}
