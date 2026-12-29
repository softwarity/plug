package agent

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Reading a workload whose image has no shell.
//
// The environment and the mounted files of a workload are read in its running
// process: `cat /proc/1/environ`, `ls` and `cat` over exec. That is the truth
// (the process has what the kubelet resolved, Secrets included, and what its
// image's own ENV adds) and it needs no right to read a Secret. A distroless
// image has none of those commands, and the agent used to fall back to the pod
// SPEC, where a Secret reference has no value and an envFrom has no keys.
//
// So the agent starts a CLONE of the workload, a PLUG POD: the workload
// container's own image, pinned to the digest its pod runs, with its env,
// envFrom, Secret / ConfigMap / projected / downwardAPI volumes at the same
// paths, its service account and its user. The kubelet and the runtime fill it
// exactly as they filled the workload: the Secrets resolved, the image's own
// ENV merged under the spec's. That image has nothing to read it with, so an
// init container of the agent's own image copies the agent binary into an
// emptyDir at /.plug, and the agent reads with it (`plug-agent cat`,
// `plug-agent ls`, helperread.go). No rule is added to the RBAC: pods create
// and pods/exec are the live mount's already.
//
// The plug pod is the live mount's helper when the session has one: on
// Kubernetes every helper is such a clone (a pod's volumes cannot be added
// afterwards, and running the workload's image as the workload's user is what
// makes the files it writes the workload's), and it is read in place. The
// workload's SHARE is the one a session normally has (mountworkload.go): it
// serves the workload's files and volumes for the session, and the
// environment is read through it. Without one (nothing to serve, --no-mount,
// an older client), a pod of its own is started for the read, and left to
// expire: the client reads the environment and the files in two verbs, and
// the second finds it there.
//
// What a plug pod's files say is the workload's: a downwardAPI item would
// describe the plug pod (its name, its labels), so it is pointed at an
// annotation of the plug pod that carries the workload's value
// (downwardItems). And what the workload's IMAGE alone declares is written
// down by an init container of that image with none of the spec's variables
// (imageEnvContainer), so the agent can leave out a variable that names a
// path of the image (leaveOutImagePaths).
//
// The workload is still read in place first; the clone is for the image that
// has no `cat`. What a clone does not run is the workload's entrypoint, so a
// variable an entrypoint script exports is not in it, which an image with no
// shell has no script to export from.

const (
	readerLabel      = "plug.reader"           // this pod is a plug pod started to read a workload
	readerOfLabel    = "plug.reader.of"        // …this workload
	readerExpiresAnn = "plug.reader.expires"   // unix seconds after which the sweep removes it
	carriesSpecAnn   = "plug.carries-workload" // a plug pod that carries this container of its workload's spec
	readerContainer  = "reader"
	// readerTTL is how long a reader pod outlives its last use: long enough for
	// a second read of the same workload to find it, short enough that the
	// workload's Secrets it mounts are gone soon after the session started.
	readerTTL = 2 * time.Minute
	// readerWait bounds the wait for the kubelet to start it.
	readerWait = 60 * time.Second
	// initNonRootUID is the user the init container copies the binary as when
	// the workload must not run as root and names no uid of its own (its
	// image's USER decides, which the agent cannot read): the agent's image
	// has no USER, so a restricted admission needs one said, and the one
	// distroless images call nonroot is as good as any for a copy into an
	// emptyDir anybody may write.
	initNonRootUID = 65532
)

// execNotFound tells the one exec failure the plug pod is the answer to: the
// command is not in the image. Anything else (403, no pod) it cannot fix.
func execNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "executable file not found")
}

// workloadSpec is what a plug pod copies from the workload's pod to be its
// clone: the container's image (pinned) and how it is pulled, its environment
// as declared, the volumes whose content the kubelet resolves from the API and
// where they are mounted, the account they are resolved for, who it runs as,
// and the node it runs on with the taints it tolerates there.
type workloadSpec struct {
	container       string
	image           string
	pullPolicy      string
	pullSecrets     []any
	env, envFrom    []any
	volumes, mounts []any
	serviceAccount  string
	// podSC and containerSC are the identity fields of the workload's pod and
	// container securityContext, nothing else of them.
	podSC, containerSC map[string]any
	node               string
	tolerations        []any
	// downward is what the plug pod's annotations carry for its downwardAPI
	// files: the WORKLOAD's values, which its rewritten items point at
	// (downwardItems), keyed by annotation.
	downward map[string]string
	// claims are the workload's data volumes, PersistentVolumeClaims mounted
	// by any of its containers, which only the workload's share mounts
	// (k8sWorkloadSharePod), each once per path it is mounted at.
	claims []claimMount
}

// claimMount is one path a workload mounts a claim at: the pod's volume (named
// as the plug pod names it) and the mount, as the workload declares them.
type claimMount struct {
	path, claim string
	volume      map[string]any
	mount       map[string]any
}

// The identity a plug pod takes from the workload, pod-wide and per
// container: everything that decides which uid and gids the process has and
// which group owns its volumes. The hardening is the plug pod's own.
var (
	podIdentityFields       = []string{"runAsUser", "runAsGroup", "runAsNonRoot", "fsGroup", "supplementalGroups", "fsGroupChangePolicy"}
	containerIdentityFields = []string{"runAsUser", "runAsGroup", "runAsNonRoot"}
)

// reservedVolumes are the names a plug pod gives its own volumes: the live
// mount's claim and the emptyDir the agent binary arrives in.
var reservedVolumes = []string{"vol", plugBinVolume}

// downwardAnnPrefix names the annotations a plug pod carries the workload's
// downward values in.
const downwardAnnPrefix = "plug.downward/"

// copyableVolume is a volume the kubelet fills from the API, which is what a
// plug pod is for. A claim is the live mount's own business (it mounts the
// one it serves, not all of them), and an emptyDir or a hostPath holds nothing
// a spec could resolve.
func copyableVolume(v map[string]any) bool {
	for _, k := range []string{"secret", "configMap", "projected", "downwardAPI"} {
		if v[k] != nil {
			return true
		}
	}
	return false
}

// pickFields is the named fields of m that are set, or nil when none is.
func pickFields(m map[string]any, fields []string) map[string]any {
	var out map[string]any
	for _, f := range fields {
		if v, ok := m[f]; ok && v != nil {
			if out == nil {
				out = map[string]any{}
			}
			out[f] = v
		}
	}
	return out
}

// workloadSpecOf takes from the workload's pod what its plug pod carries. A
// volume named like one the plug pod has of its own (reservedVolumes) is
// renamed, with its mounts. Mounts are left out when they would sit where the
// plug pod needs its own files: the ServiceAccount token the plug pod does not
// mount, the live mount's /mnt/vol, and the agent binary's /.plug. The
// downwardAPI items are pointed at the workload's values (downwardItems), and
// the claims are set apart for the one plug pod that mounts them all, the
// workload's share.
func workloadSpecOf(pod k8sPodObject, container string) workloadSpec {
	c := podContainer(pod, container)
	var w workloadSpec
	if c == nil {
		return w
	}
	w.container = asString(c["name"])
	w.env, _ = c["env"].([]any)
	w.envFrom, _ = c["envFrom"].([]any)
	spec := asMap(pod["spec"])
	w.serviceAccount = asString(spec["serviceAccountName"])
	w.image = workloadImage(asString(c["image"]), containerImageID(pod, w.container))
	w.pullPolicy = asString(c["imagePullPolicy"])
	w.pullSecrets = asSlice(spec["imagePullSecrets"])
	w.podSC = pickFields(asMap(spec["securityContext"]), podIdentityFields)
	w.containerSC = pickFields(asMap(c["securityContext"]), containerIdentityFields)
	w.node = asString(spec["nodeName"])
	w.tolerations = asSlice(spec["tolerations"])
	taken := map[string]bool{}
	for _, r := range reservedVolumes {
		taken[r] = true
	}
	rename := map[string]string{}
	claimVol := map[string]map[string]any{}
	for _, v := range asSlice(spec["volumes"]) {
		vm := asMap(v)
		name := asString(vm["name"])
		pvc := asMap(vm["persistentVolumeClaim"])
		if !copyableVolume(vm) && asString(pvc["claimName"]) == "" {
			continue
		}
		as := name
		for i := 0; taken[as]; i++ {
			as = fitLabel("w" + strconv.Itoa(i) + "-" + name)
		}
		taken[as] = true
		cp := map[string]any{}
		for k, x := range vm {
			cp[k] = x
		}
		cp["name"] = as
		if pvc != nil {
			claimVol[name] = cp
			continue
		}
		rename[name] = as
		w.volumes = append(w.volumes, cp)
	}
	// The claims, wherever the pod mounts them: every container's.
	seen := map[string]bool{}
	for _, ct := range asSlice(spec["containers"]) {
		for _, m := range asSlice(asMap(ct)["volumeMounts"]) {
			mm := asMap(m)
			vol, p := claimVol[asString(mm["name"])], asString(mm["mountPath"])
			if vol == nil || seen[p] || readerPathTaken(p) {
				continue
			}
			seen[p] = true
			cp := map[string]any{}
			for k, x := range mm {
				cp[k] = x
			}
			cp["name"] = vol["name"]
			w.claims = append(w.claims, claimMount{path: p, claim: asString(asMap(vol["persistentVolumeClaim"])["claimName"]), volume: vol, mount: cp})
		}
	}
	used := map[string]bool{}
	for _, m := range asSlice(c["volumeMounts"]) {
		mm := asMap(m)
		as, ok := rename[asString(mm["name"])]
		p := asString(mm["mountPath"])
		if !ok || isServiceAccountMount(p) || readerPathTaken(p) {
			continue
		}
		cp := map[string]any{}
		for k, x := range mm {
			cp[k] = x
		}
		cp["name"] = as
		w.mounts = append(w.mounts, cp)
		used[as] = true
	}
	// A volume none of whose mounts survived is not carried either.
	kept := w.volumes[:0]
	for _, v := range w.volumes {
		if used[asString(asMap(v)["name"])] {
			kept = append(kept, v)
		}
	}
	w.volumes = kept
	// Only the volumes carried: the token's projection the plug pod leaves
	// out would add an annotation for nothing.
	for _, v := range w.volumes {
		w.downwardItems(asMap(v), pod, c)
	}
	return w
}

// downwardItems points the downwardAPI items of a copied volume (a downwardAPI
// volume, or a projected one's downwardAPI sources) at annotations of the plug
// pod that carry the WORKLOAD's values. Left alone, the kubelet would write the
// plug pod's own name, labels and uid into those files, and its resources
// (none) for a resourceFieldRef: the files describe the pod they are in. An
// item whose value is not on the workload's pod (a limit it does not set is
// the node's allocatable, the same node) stays as it is. The volume is a copy
// already; the nested items are copied before they change.
func (w *workloadSpec) downwardItems(vol map[string]any, pod k8sPodObject, c map[string]any) {
	rewrite := func(items []any) []any {
		out := make([]any, len(items))
		for i, it := range items {
			im := asMap(it)
			out[i] = it
			var v string
			var ok bool
			if f := asMap(im["fieldRef"]); f != nil {
				v, ok = fieldRefValue(pod, asString(f["fieldPath"]))
			} else if r := asMap(im["resourceFieldRef"]); r != nil {
				target := c
				if cn := asString(r["containerName"]); cn != "" {
					target = podContainer(pod, cn)
				}
				v, ok = resourceFieldRefValue(target, asString(r["resource"]), divisorString(r["divisor"]))
			}
			if !ok {
				continue
			}
			if w.downward == nil {
				w.downward = map[string]string{}
			}
			key := downwardAnnPrefix + strconv.Itoa(len(w.downward))
			w.downward[key] = v
			cp := map[string]any{}
			for k, x := range im {
				if k != "fieldRef" && k != "resourceFieldRef" {
					cp[k] = x
				}
			}
			cp["fieldRef"] = map[string]any{"fieldPath": "metadata.annotations['" + key + "']"}
			out[i] = cp
		}
		return out
	}
	if d := asMap(vol["downwardAPI"]); d != nil {
		cp := map[string]any{}
		for k, x := range d {
			cp[k] = x
		}
		cp["items"] = rewrite(looseSlice(d["items"]))
		vol["downwardAPI"] = cp
	}
	if pr := asMap(vol["projected"]); pr != nil {
		var sources []any
		for _, src := range looseSlice(pr["sources"]) {
			sm := asMap(src)
			if d := asMap(sm["downwardAPI"]); d != nil {
				scp := map[string]any{}
				for k, x := range sm {
					scp[k] = x
				}
				dcp := map[string]any{}
				for k, x := range d {
					dcp[k] = x
				}
				dcp["items"] = rewrite(looseSlice(d["items"]))
				scp["downwardAPI"] = dcp
				src = scp
			}
			sources = append(sources, src)
		}
		cp := map[string]any{}
		for k, x := range pr {
			cp[k] = x
		}
		cp["sources"] = sources
		vol["projected"] = cp
	}
}

// containerImageID is what the kubelet reports the named container of the pod
// runs: status.containerStatuses[].imageID, "" when it is not said.
func containerImageID(pod k8sPodObject, container string) string {
	for _, cs := range asSlice(asMap(pod["status"])["containerStatuses"]) {
		if m := asMap(cs); asString(m["name"]) == container {
			return asString(m["imageID"])
		}
	}
	return ""
}

// workloadImage is the image a clone runs: the spec's, pinned to the digest
// the workload's pod actually runs, so a tag moved since it started cannot
// hand the clone another image (another ENV, another USER). The digest is
// taken only when the runtime reports one for the SAME repository (a node may
// know an image under several names, and another registry would need other
// credentials); a locally loaded image reports no digest at all. Then the spec
// stands, as written.
func workloadImage(spec, imageID string) string {
	if spec == "" || strings.Contains(spec, "@") {
		return spec
	}
	id := strings.TrimPrefix(imageID, "docker-pullable://")
	at := strings.Index(id, "@sha256:")
	if at < 0 || !isHex(id[at+len("@sha256:"):], 64) || imageRepo(id) != imageRepo(spec) {
		return spec
	}
	return stripTag(spec) + id[at:]
}

// stripTag is an image reference without its tag: a colon after the last
// slash is a tag, one before it a registry's port.
func stripTag(ref string) string {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i]
	}
	return ref
}

// imageRepo spells a reference's repository in full, without tag or digest,
// so the short Docker Hub forms compare equal to the long ones the runtime
// reports (nginx, library/nginx, docker.io/library/nginx).
func imageRepo(ref string) string {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	ref = stripTag(ref)
	first, _, ok := strings.Cut(ref, "/")
	switch {
	case !ok:
		return "docker.io/library/" + ref
	case first == "index.docker.io":
		return "docker.io/" + strings.TrimPrefix(ref, "index.docker.io/")
	case !strings.ContainsAny(first, ".:") && first != "localhost":
		return "docker.io/" + ref
	}
	return ref
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// asInt64 reads a number out of a decoded pod (float64) or one built here.
func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

// uid is the uid the workload's spec gives its container, the container's
// word over the pod's; false when neither says (the image's USER decides).
func (w workloadSpec) uid() (int64, bool) {
	for _, sc := range []map[string]any{w.containerSC, w.podSC} {
		if n, ok := asInt64(sc["runAsUser"]); ok {
			return n, true
		}
	}
	return 0, false
}

// nonRoot is the spec's runAsNonRoot, the container's word over the pod's.
func (w workloadSpec) nonRoot() bool {
	for _, sc := range []map[string]any{w.containerSC, w.podSC} {
		if v, ok := sc["runAsNonRoot"].(bool); ok {
			return v
		}
	}
	return false
}

// mayBeRoot is a clone whose process may start as root: neither a non-root
// promise nor a non-zero uid in the spec, so the image's USER decides, and it
// may be root (an image whose entrypoint drops to its user later, as many
// database images do).
func (w workloadSpec) mayBeRoot() bool {
	if uid, ok := w.uid(); ok {
		return uid == 0
	}
	return !w.nonRoot()
}

// fitLabel keeps a volume name within the 63 characters a DNS label allows.
func fitLabel(s string) string {
	if len(s) > 63 {
		return s[:63]
	}
	return s
}

// readerPathTaken is a mount path the plug pod cannot give away: the live
// mount's volume, the directory the agent binary arrives in, and the root.
func readerPathTaken(p string) bool {
	p = path.Clean(p)
	for _, own := range []string{mountVolumePath, plugBinDir} {
		if p == own || strings.HasPrefix(p, own+"/") {
			return true
		}
	}
	return p == "/"
}

// hardened is the securityContext every container of a plug pod has: no
// escalation, the capabilities given (none but what is added), the runtime's
// seccomp profile. What the `restricted` Pod Security profile asks of a
// container, the uid aside.
func hardened(add ...string) map[string]any {
	caps := map[string]any{"drop": []string{"ALL"}}
	if len(add) > 0 {
		caps["add"] = add
	}
	return map[string]any{
		"allowPrivilegeEscalation": false,
		"capabilities":             caps,
		"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
	}
}

// imageEnvContainer is the plug pod's second init container: the workload's
// image, the workload's identity, and none of the spec's variables, so that
// what it writes to imageEnvFile (plug-agent env-dump) is what the IMAGE
// declares. The agent reads it to leave out a variable only the image sets to
// a path of the image (imageOnlyPaths): distroless's SSL_CERT_FILE names a
// bundle that is not on the developer's machine. It runs after the copy, on
// the binary the copy brought.
func (w workloadSpec) imageEnvContainer() map[string]any {
	sc := hardened()
	for k, v := range w.containerSC {
		sc[k] = v
	}
	c := map[string]any{
		"name":            "image-env",
		"image":           w.image,
		"command":         []string{helperBinary, "env-dump", imageEnvFile},
		"volumeMounts":    []any{map[string]any{"name": plugBinVolume, "mountPath": plugBinDir}},
		"securityContext": sc,
	}
	if w.pullPolicy != "" {
		c["imagePullPolicy"] = w.pullPolicy
	}
	return c
}

// initContainer copies the agent binary from the agent's image into the
// emptyDir the clone runs it from. It runs as the workload's uid when the spec
// names a non-root one, as initNonRootUID when the workload must not be root
// and names none (a restricted admission refuses a container that may be
// root), and as the pod says otherwise: the copy needs no identity, an
// emptyDir is writable by all.
func (w workloadSpec) initContainer(agentImage string) map[string]any {
	sc := hardened()
	if uid, ok := w.uid(); ok && uid != 0 {
		sc["runAsUser"], sc["runAsNonRoot"] = uid, true
	} else if w.nonRoot() {
		sc["runAsUser"], sc["runAsNonRoot"] = int64(initNonRootUID), true
	}
	return map[string]any{
		"name":            plugBinVolume,
		"image":           agentImage,
		"command":         []string{agentBinary, "copy-self", helperBinary},
		"volumeMounts":    []any{map[string]any{"name": plugBinVolume, "mountPath": plugBinDir}},
		"securityContext": sc,
	}
}

// applyTo makes a plug pod the workload's clone. Its one container runs the
// workload's image (the command the caller set, under /.plug) with the
// workload's identity added to the plug pod's hardening, the init container
// that brings the binary and the one that writes down the image's ENV. The workload's env and envFrom go FIRST,
// so the plug pod's own variables, declared after, win a name both use; its
// volumes and mounts beside the pod's own; its service account, without the
// token mount (the plug pod never calls the API, and the workload's own token
// is not one of the files handed over); its pull secrets, its node and the
// taints it tolerates there, where the image is already pulled; and in its
// annotations the workload's downward values its files point at.
func (w workloadSpec) applyTo(pod map[string]any, agentImage string) {
	spec := asMap(pod["spec"])
	c := asMap(looseSlice(spec["containers"])[0])
	c["image"] = w.image
	if w.pullPolicy != "" {
		c["imagePullPolicy"] = w.pullPolicy
	}
	sc := asMap(c["securityContext"])
	if sc == nil {
		sc = hardened()
	}
	for k, v := range w.containerSC {
		sc[k] = v
	}
	c["securityContext"] = sc
	env := append([]any{}, w.env...)
	for _, e := range looseSlice(c["env"]) {
		env = append(env, e)
	}
	if len(env) > 0 {
		c["env"] = env
	}
	if len(w.envFrom) > 0 {
		c["envFrom"] = w.envFrom
	}
	mounts := append(looseSlice(c["volumeMounts"]), map[string]any{"name": plugBinVolume, "mountPath": plugBinDir})
	c["volumeMounts"] = append(mounts, w.mounts...)
	volumes := append(looseSlice(spec["volumes"]), map[string]any{"name": plugBinVolume, "emptyDir": map[string]any{}})
	spec["volumes"] = append(volumes, w.volumes...)
	spec["initContainers"] = []any{w.initContainer(agentImage), w.imageEnvContainer()}
	if len(w.podSC) > 0 {
		spec["securityContext"] = w.podSC
	}
	if w.serviceAccount != "" {
		spec["serviceAccountName"] = w.serviceAccount
	}
	spec["automountServiceAccountToken"] = false
	if len(w.pullSecrets) > 0 {
		spec["imagePullSecrets"] = w.pullSecrets
	}
	if w.node != "" {
		spec["nodeName"] = w.node
	}
	if len(w.tolerations) > 0 {
		spec["tolerations"] = w.tolerations
	}
	meta := asMap(pod["metadata"])
	ann := map[string]any{}
	switch a := meta["annotations"].(type) {
	case map[string]any:
		ann = a
	case map[string]string:
		for k, v := range a {
			ann[k] = v
		}
	}
	ann[carriesSpecAnn] = w.container
	for k, v := range w.downward {
		ann[k] = v
	}
	meta["annotations"] = ann
}

// looseSlice reads the slices k8sMountPod builds ([]map[string]any, []map[string]string)
// and the ones decoded from JSON ([]any) alike.
func looseSlice(v any) []any {
	switch s := v.(type) {
	case []any:
		return s
	case []map[string]any:
		out := make([]any, len(s))
		for i, x := range s {
			out[i] = x
		}
		return out
	case []map[string]string:
		out := make([]any, len(s))
		for i, x := range s {
			m := map[string]any{}
			for k, y := range x {
				m[k] = y
			}
			out[i] = m
		}
		return out
	}
	return nil
}

// readerPodName is one name per workload, so a second session reading the
// same workload finds the pod the first one started instead of starting
// another.
func readerPodName(name string) string { return fitClusterName("plug-read-" + name) }

// k8sReaderPod is the plug pod with no volume: the workload's clone holding,
// on the workload's node (nodeName: where its image is pulled, and of the
// architecture it was built for), with the expiry the sweep reads.
func k8sReaderPod(ns, pod, name, agentImage string, w workloadSpec, now time.Time) map[string]any {
	body := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      pod,
			"namespace": ns,
			"labels": map[string]string{
				"app":         "plug-reader",
				readerLabel:   "1",
				readerOfLabel: name,
			},
			"annotations": map[string]any{
				readerExpiresAnn: strconv.FormatInt(now.Add(readerTTL).Unix(), 10),
			},
		},
		"spec": map[string]any{
			"restartPolicy":                 "Never",
			"enableServiceLinks":            false,
			"terminationGracePeriodSeconds": 1,
			"containers": []any{map[string]any{
				"name":            readerContainer,
				"command":         []string{helperBinary, "hold"},
				"securityContext": hardened(),
			}},
		},
	}
	w.applyTo(body, agentImage)
	return body
}

// workloadReader is a plug pod the agent can read a workload through.
type workloadReader struct {
	pod, container string
	// started: this call started it (a reader pod), rather than finding the
	// session's mount helper or a reader another verb started.
	started bool
}

// exec is the execFunc that reads through the plug pod: the agent binary in
// front of what would have been exec'd in the workload.
func (r workloadReader) exec(ns string) execFunc {
	return func(argv ...string) ([]byte, error) {
		out, _, err := k8sExecOutput(ns, r.pod, r.container, append([]string{helperBinary}, argv...)...)
		return out, err
	}
}

// k8sWorkloadReader finds or starts the plug pod to read the workload name
// through: a mount helper that carries its spec (the session's share, or a
// volume's helper), then a reader pod still there, then a new one. The error
// says why there is none, in a line a session can print as it is.
func k8sWorkloadReader(ns, name string, wpod *k8sWorkloadPod, wc int) (workloadReader, error) {
	if r, ok := k8sFindClone(ns, name, wpod.Spec.Containers[wc].Name); ok {
		return r, nil
	}
	return k8sEnsureReaderPod(ns, name, wpod, wc, time.Now())
}

// k8sFindClone is a running mount helper of the workload that carries the
// named container's spec, without starting anything: the share a session
// mounted (mount-workload) is one, and so is a volume's helper.
func k8sFindClone(ns, name, container string) (workloadReader, bool) {
	var helpers struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				Annotations       map[string]string `json:"annotations"`
				DeletionTimestamp string            `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	sel := url.QueryEscape(mountLabel + "=1," + mountOfLabel + "=" + name)
	if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods?labelSelector="+sel, nil, &helpers); err == nil && code == 200 {
		for _, h := range helpers.Items {
			if h.Metadata.Annotations[carriesSpecAnn] == container && h.Status.Phase == "Running" && h.Metadata.DeletionTimestamp == "" {
				return workloadReader{pod: h.Metadata.Name, container: "mount"}, true
			}
		}
	}
	return workloadReader{}, false
}

// k8sImageEnv is the environment the workload's IMAGE declares, as the plug
// pod's image-env init container wrote it down; false when there is none to
// read (a plug pod an older agent started, or one whose init container could
// not write).
func k8sImageEnv(ns string, r workloadReader) (map[string]string, bool) {
	out, err := r.exec(ns)("cat", imageEnvFile)
	if err != nil || len(out) == 0 {
		return nil, false
	}
	env := map[string]string{}
	for _, kv := range procEnviron(out) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env, true
}

// k8sEnsureReaderPod reuses the workload's reader pod if one runs (pushing its
// expiry back, so the sweep does not take it mid-read), and starts one
// otherwise, waiting for the kubelet to have resolved it.
func k8sEnsureReaderPod(ns, name string, wpod *k8sWorkloadPod, wc int, now time.Time) (workloadReader, error) {
	pod := readerPodName(name)
	var cur struct {
		Metadata struct {
			DeletionTimestamp string `json:"deletionTimestamp"`
		} `json:"metadata"`
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	}
	if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/"+pod, nil, &cur); err == nil && code == 200 {
		alive := cur.Metadata.DeletionTimestamp == "" && (cur.Status.Phase == "Running" || cur.Status.Phase == "Pending" || cur.Status.Phase == "")
		if alive {
			// Running, or still starting for another session that reads the
			// same workload at the same moment: note the use, so the sweep
			// does not take it mid-read, and read it once it runs.
			noteReaderUse(pod, now)
			if err := k8sWaitReaderPod(ns, pod, readerWait); err != nil {
				// One that cannot start is not kept for the next try to find.
				_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+pod, nil, nil)
				return workloadReader{}, err
			}
			return workloadReader{pod: pod, container: readerContainer}, nil
		}
		// Ended, or on its way out: a new one takes the name.
		if err := k8sDeletePodAndWait(ns, pod, 30*time.Second); err != nil {
			return workloadReader{}, fmt.Errorf("replacing the reader pod %s: %v", pod, err)
		}
	}
	raw, err := k8sRawPod(ns, wpod.Metadata.Name)
	if err != nil {
		return workloadReader{}, fmt.Errorf("reading pod %s: %v", wpod.Metadata.Name, err)
	}
	w := workloadSpecOf(raw, wpod.Spec.Containers[wc].Name)
	if w.image == "" {
		return workloadReader{}, fmt.Errorf("pod %s names no image for its container %s", wpod.Metadata.Name, wpod.Spec.Containers[wc].Name)
	}
	image, err := k8sHelperImage()
	if err != nil {
		return workloadReader{}, fmt.Errorf("cannot tell the image that brings the reader pod plug's binary (%v)", err)
	}
	body := k8sReaderPod(ns, pod, name, image, w, now)
	noteReaderUse(pod, now)
	code, err := k8sAPI("POST", "/api/v1/namespaces/"+ns+"/pods", body, nil)
	switch {
	case code == 403:
		return workloadReader{}, errors.New("the agent's RBAC cannot create pods (pods: create), which reading it through a plug pod takes - re-apply deploy/plug-k8s.yaml")
	case code == 409:
		// Another verb started it a moment ago: read it once it runs.
	case err != nil:
		return workloadReader{}, fmt.Errorf("creating the reader pod: %v", err)
	}
	if err := k8sWaitReaderPod(ns, pod, readerWait); err != nil {
		_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+pod, nil, nil)
		return workloadReader{}, err
	}
	return workloadReader{pod: pod, container: readerContainer, started: true}, nil
}

// k8sWaitReaderPod waits for the reader pod to run. A pod the kubelet cannot
// start (a Secret or a key the copied spec references and that is not there,
// an image it cannot pull, an init container that could not bring the binary)
// says so at once, in the kubelet's own words: no point waiting the minute
// out.
func k8sWaitReaderPod(ns, pod string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		var p k8sPodState
		if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/"+pod, nil, &p); err == nil && code == 200 {
			if p.Status.Phase == "Running" {
				return nil
			}
			if why := p.startFailure(); why != "" {
				return fmt.Errorf("the reader pod %s cannot start: %s", pod, why)
			}
			if p.Status.Phase == "Failed" || p.Status.Phase == "Succeeded" {
				return fmt.Errorf("the reader pod %s ended (%s) before it could be read", pod, p.Status.Phase)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the reader pod %s was not running after %s", pod, d)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// k8sPodState is what the waits read of a plug pod: its phase and address,
// and where each of its containers, the init container first, stands.
type k8sPodState struct {
	Status struct {
		Phase                 string              `json:"phase"`
		PodIP                 string              `json:"podIP"`
		InitContainerStatuses []k8sContainerState `json:"initContainerStatuses"`
		ContainerStatuses     []k8sContainerState `json:"containerStatuses"`
	} `json:"status"`
}

type k8sContainerState struct {
	Name  string `json:"name"`
	State struct {
		Waiting *struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"waiting"`
		Terminated *struct {
			Reason   string `json:"reason"`
			Message  string `json:"message"`
			ExitCode int    `json:"exitCode"`
		} `json:"terminated"`
	} `json:"state"`
}

// startFailure is why the kubelet will not start the pod, in its words, ""
// while it still may: an init container that cannot be pulled or that
// failed, a container in a state no amount of waiting fixes.
func (p k8sPodState) startFailure() string {
	words := func(reason, msg string) string {
		if msg = strings.TrimSpace(msg); msg != "" {
			return reason + ": " + msg
		}
		return reason
	}
	for _, cs := range p.Status.InitContainerStatuses {
		if w := cs.State.Waiting; w != nil && readerWaitFatal(w.Reason) {
			return "its init container " + cs.Name + ", which brings the agent binary: " + words(w.Reason, w.Message)
		}
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return fmt.Sprintf("its init container %s, which brings the agent binary, failed (exit code %d): %s", cs.Name, t.ExitCode, words(t.Reason, t.Message))
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && readerWaitFatal(w.Reason) {
			return words(w.Reason, w.Message)
		}
	}
	return ""
}

// readerWaitFatal is a waiting reason no amount of waiting fixes.
func readerWaitFatal(reason string) bool {
	switch reason {
	case "CreateContainerConfigError", "CreateContainerError", "InvalidImageName", "ErrImagePull", "ImagePullBackOff",
		"ErrImageNeverPull", "RunContainerError", "CrashLoopBackOff":
		return true
	}
	return false
}

// k8sReadEnvThrough reads the workload's environment in its plug pod, with
// the workload's own values put back where the plug pod resolved its own.
// /proc/self/environ, not /proc/1: an exec'd process is given the container's
// environment, and reading its own needs no right over PID 1, which a mount
// helper that dropped to the volume's owner would not grant.
func k8sReadEnvThrough(ns string, r workloadReader, raw k8sPodObject, container string) ([]string, error) {
	out, err := r.exec(ns)("cat", "/proc/self/environ")
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("the reader pod's environment came back empty")
	}
	return workloadEnvOverrides(raw, podContainer(raw, container), procEnviron(out)), nil
}

// k8sSweepReaderPods removes the reader pods past their expiry: each is a
// copy of a workload's Secrets nobody reads any more.
func k8sSweepReaderPods(ns string, now time.Time) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if _, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods?labelSelector="+url.QueryEscape(readerLabel+"=1"), nil, &list); err != nil {
		return
	}
	for _, p := range list.Items {
		exp, err := strconv.ParseInt(p.Metadata.Annotations[readerExpiresAnn], 10, 64)
		if err == nil && now.Unix() < exp {
			continue
		}
		if last, used := readerLastUse(p.Metadata.Name); used && now.Before(last.Add(readerTTL)) {
			continue
		}
		_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+p.Metadata.Name, nil, nil)
		forgetReaderUse(p.Metadata.Name)
	}
}

// readerUseDir is where the agent notes when it last read through a reader
// pod, one empty file per pod, its time the note.
//
// The pod carries the moment it expires in an annotation, written when it is
// created. A second read was meant to push that back by patching the pod, and
// the Role this agent is deployed with grants no patch on pods: the API
// answered 403, the answer was dropped, and a pod in use was removed two
// minutes after it was made, in the middle of whatever was reading through it.
// The use is noted here instead, where the verb that reads and the sweep that
// removes both see it, and nothing is asked of the cluster that it does not
// grant. A note that is not there (another replica read, the agent restarted)
// leaves the annotation to decide, as it did.
var readerUseDir = "/tmp/plug-readers"

func noteReaderUse(pod string, now time.Time) {
	if os.MkdirAll(readerUseDir, 0o700) != nil {
		return
	}
	f := filepath.Join(readerUseDir, pod)
	if os.WriteFile(f, nil, 0o600) == nil {
		_ = os.Chtimes(f, now, now)
	}
}

func readerLastUse(pod string) (time.Time, bool) {
	fi, err := os.Stat(filepath.Join(readerUseDir, pod))
	if err != nil {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}

func forgetReaderUse(pod string) { _ = os.Remove(filepath.Join(readerUseDir, pod)) }
