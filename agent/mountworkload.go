package agent

import (
	"encoding/json"
	"path"
	"sort"
	"strings"
)

// The workload's SHARE, on Kubernetes: everything the workload mounts that
// plug hands over, served live by one clone for the length of a session.
//
// The files a workload mounts from the API (Secret, ConfigMap, projected,
// downwardAPI) used to be copied once at session start, and they
// went stale: the kubelet updates those volumes in a running pod, and renews
// a projected service account token before it expires (a Vault, an AWS or a
// GCP audience expires for real). Worse, a token read in a short-lived reader
// pod is bound to that pod, and the API refuses it once the pod is gone. And
// the copy left the workload's Secrets in clear on the developer's disk.
//
// So the session's clone serves them where the kubelet keeps them current.
// The clone (workloadreader.go) mounts each of those volumes a second time,
// read-only, under liveRoot at the workload's path (/.plug/live/etc/tls), and
// each data volume (a claim) there too, read-write as
// the workload has it; ONE mount-serve serves liveRoot as ONE share. The
// developer's machine mounts that share once, at a session directory R, so a
// cluster path P is R/P: the layout the copy and the per-volume mounts had,
// and the variables and arguments are repointed the same way. A file mount
// stays read-only through SMB because the clone's kernel refuses the write
// (the mount is readOnly), not because of anything the server decides; the
// kubelet's `..data` links are relative and inside the share, which the
// server follows (its root is an os.Root, which follows a link that stays
// in it), and the nested mount points are plain directories to it.
//
// The clone runs as the workload (its securityContext), so what a developer
// writes to a data volume is the workload's; one started as root becomes the
// owner of the first data volume (smbOwnerOfEnv), as a volume's helper becomes
// the owner of its volume (serveIdentity).
//
//	mount-workload <name> <agent-port> <password> [<path>,<path>…]
//	    start the share of the workload <name> for the session whose
//	    liveness forward is <agent-port>, behind <password> (minted by the
//	    client, as for mount-volume), leaving out the file mounts and data
//	    volumes at or under the paths listed (--no-mount=/a,/b). Answers "# " notes (what is not
//	    served and why), then one line: mounted host=<h> port=445 share=vol
//	    user=<u>, followed by file=<path> for each file mount and
//	    volume=<path> for each data volume it serves; "none" when there is
//	    nothing to serve. "error: unsupported: …" off Kubernetes, where the
//	    volumes keep their helpers and the files their copy.
//
// It is a mount helper like a volume's (mountLabel, the session owner, a
// Service in front for the name), named for the token mountWorkloadVolume in
// place of a volume, so mount-status, unmount-volume, the dial and the sweep
// treat it as any other. It is also the plug pod env-of reads the
// workload through when its image has no `cat` (k8sFindClone), for as long as
// the session lasts: no reader pod expires under it.
const (
	liveRoot = plugBinDir + "/live"
	// mountWorkloadVolume is what the share is known as where a volume would
	// be named: a token no claim and no path can be (a Kubernetes name has no
	// underscore, a path starts with a slash).
	mountWorkloadVolume = "_workload"
	smbRootEnv          = "PLUG_SMB_ROOT"     // what mount-serve serves, when not mountVolumePath
	smbOwnerOfEnv       = "PLUG_SMB_OWNER_OF" // whose owner a root mount-serve becomes, when not its root
)

func doMountWorkload(cmd []string) {
	if (len(cmd) != 4 && len(cmd) != 5) || !nameRe.MatchString(cmd[1]) || !passArgOK(cmd[3]) {
		answer("error: usage: mount-workload <name> <agent-port> <password> [<path>,<path>…]")
	}
	if !portArgOK(cmd[2]) {
		answer("error: %q is not a valid port", cmd[2])
	}
	leaveOut := map[string]bool{}
	if len(cmd) == 5 {
		leaveOut = parseLeaveOut(cmd[4])
	}
	if k8sAvailable() {
		k8sMountWorkload(k8sNamespace(), cmd[1], cmd[2], cmd[3], leaveOut)
	}
	if dockerAvailable() {
		self, err := dockerSelf()
		if err != nil {
			answer("error: cannot identify this agent: %v", err)
		}
		if self.service != "" && swarmManager() {
			swarmMountWorkload(cmd[1], cmd[2], cmd[3], leaveOut, self)
		}
		dockerMountWorkload(cmd[1], cmd[2], cmd[3], leaveOut, self)
	}
	answer("error: unsupported: this agent has no orchestrator access, so it has no share to start")
}

// parseLeaveOut reads the paths --no-mount=/a,/b named.
func parseLeaveOut(s string) map[string]bool {
	out := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		if !strings.HasPrefix(p, "/") || !volumeArgOK(p) {
			answer("error: %q is not an absolute path to leave out", p)
		}
		out[path.Clean(p)] = true
	}
	return out
}

// swarmShareFiles retargets a service's secrets or configs, as its spec
// declares them, under liveRoot: each entry whole (id, name, owner, mode) with
// only its file's name moved to liveRoot plus where the workload has it (an
// absolute target as it is, a bare one under root). Returns the entries for
// the helper's spec and the workload's paths, left-out ones dropped and a path
// a reply cannot carry noted.
func swarmShareFiles(raws []json.RawMessage, nameKey, root string, leaveOut map[string]bool) (entries []any, paths, notes []string) {
	for _, raw := range raws {
		var e map[string]any
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		file, _ := e["File"].(map[string]any)
		target, _ := file["Name"].(string)
		if target == "" {
			target, _ = e[nameKey].(string)
		}
		if target == "" {
			continue
		}
		dest := path.Clean(swarmFileTarget(target, root))
		if leftOut(dest, leaveOut) {
			continue
		}
		if !volumeArgOK(dest) {
			notes = append(notes, dest+": not served live, its path does not fit the reply")
			continue
		}
		if file == nil {
			file = map[string]any{"UID": "0", "GID": "0", "Mode": 0o444}
		}
		file["Name"] = liveRoot + dest
		e["File"] = file
		entries = append(entries, e)
		paths = append(paths, dest)
	}
	return entries, paths, notes
}

// swarmMountWorkload starts the share of the service behind name: one helper
// service carrying the service's own secrets and configs, each as a file at
// its path under liveRoot (Swarm mounts them read-only), and its data volumes
// there too, placed on the node of the service's last task, where a local
// volume lives. The helper is the agent's image, so a service with no shell
// is served like any other, and one scaled to zero by a takeover too: the
// secrets come from the store, not from a task. No service behind the name
// answers "none".
func swarmMountWorkload(name, agentPort, pass string, leaveOut map[string]bool, self selfInfo) {
	w, found := swarmWorkloadMounts(name, self)
	own := swarmWorkloadOwner(name, self)
	if !found || own == nil {
		answer("none")
	}
	var svc struct {
		Spec struct {
			TaskTemplate struct {
				ContainerSpec struct {
					Secrets []json.RawMessage `json:"Secrets"`
					Configs []json.RawMessage `json:"Configs"`
				} `json:"ContainerSpec"`
			} `json:"TaskTemplate"`
		} `json:"Spec"`
	}
	if code, err := swarmService(own.id, &svc); err != nil || code != 200 {
		answer("error: reading the service behind %q: status %d, %v", name, code, err)
	}
	cs := svc.Spec.TaskTemplate.ContainerSpec
	secrets, spaths, snotes := swarmShareFiles(cs.Secrets, "SecretName", secretsMount, leaveOut)
	configs, cpaths, cnotes := swarmShareFiles(cs.Configs, "ConfigName", "", leaveOut)
	plan := sharePlan{files: append(spaths, cpaths...), notes: append(snotes, cnotes...)}
	sort.Strings(plan.files)
	var specs []map[string]any
	ownerOf := ""
	for _, dest := range dataVolumePaths(w.mounts) {
		if leftOut(path.Clean(dest), leaveOut) {
			continue
		}
		m, _ := pickDockerMount(dest, w.mounts)
		if m == nil {
			continue
		}
		spec := mountSpec(m)
		spec["Target"] = liveRoot + path.Clean(dest)
		specs = append(specs, spec)
		plan.paths = append(plan.paths, path.Clean(dest))
		if ownerOf == "" {
			ownerOf = liveRoot + path.Clean(dest)
		}
	}
	if plan.empty() {
		answer("%s", shareReply("", pass, plan))
	}
	nets := self.overlayNets()
	if len(nets) == 0 {
		answer("error: the agent is on no overlay network: attach it to the overlay your services use")
	}
	helper := mountHelperName(name, mountWorkloadVolume, agentPort)
	env := []string{smbRootEnv + "=" + liveRoot}
	if ownerOf != "" {
		env = append(env, smbOwnerOfEnv+"="+ownerOf)
	}
	swarmStartHelper(self, mountNetwork(nets), helper, name, mountWorkloadVolume, agentPort, pass, w, specs, secrets, configs, env)
	answer("%s", shareReply(helper, pass, plan))
}

// dockerSharePlan is what the share of a container serves, on plain Docker
// and Compose: its secret files (the binds under /run/secrets),
// read-only, and its data volumes (dataVolumePaths), as the
// container has them. Each comes with the mount the helper is given for it,
// at the same path under liveRoot. A path the session leaves out is not
// mounted; one a reply cannot carry as one token is left out, said.
func dockerSharePlan(mounts []dockerMount, leaveOut map[string]bool) (plan sharePlan, specs []map[string]any, ownerOf string) {
	data := map[string]bool{}
	for _, p := range dataVolumePaths(mounts) {
		data[p] = true
	}
	sorted := append([]dockerMount(nil), mounts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Destination < sorted[j].Destination })
	for i := range sorted {
		m := &sorted[i]
		dest := path.Clean(m.Destination)
		secret := m.Type == "bind" && strings.HasPrefix(dest, secretsMount+"/")
		if (!secret && !data[m.Destination]) || leftOut(dest, leaveOut) {
			continue
		}
		if !volumeArgOK(dest) {
			plan.notes = append(plan.notes, dest+": not served live, its path does not fit the reply")
			continue
		}
		spec := mountSpec(m)
		spec["Target"] = liveRoot + dest
		if secret {
			// Read-only by the kernel: the server has one setting for the
			// whole share, and the volumes beside are written.
			spec["ReadOnly"] = true
			plan.files = append(plan.files, dest)
		} else {
			plan.paths = append(plan.paths, dest)
			if ownerOf == "" {
				ownerOf = liveRoot + dest
			}
		}
		specs = append(specs, spec)
	}
	return plan, specs, ownerOf
}

// dockerMountWorkload starts the share of the container behind name: one
// helper with every secret file and every data volume of the plan under
// liveRoot, and mount-serve on liveRoot. The container is the parked one or
// the running one, as for a volume (dockerWorkloadMounts); none behind the
// name answers "none".
func dockerMountWorkload(name, agentPort, pass string, leaveOut map[string]bool, self selfInfo) {
	w, found := dockerWorkloadMounts(name, self)
	if !found {
		answer("none")
	}
	plan, specs, ownerOf := dockerSharePlan(w.mounts, leaveOut)
	if plan.empty() {
		answer("%s", shareReply("", pass, plan))
	}
	nets := self.attachableNets()
	if len(nets) == 0 {
		answer("error: the agent is on no network a mount helper can join: put it on the " +
			"application network (an attachable overlay, or the Compose network your services share)")
	}
	helper := mountHelperName(name, mountWorkloadVolume, agentPort)
	env := []string{smbRootEnv + "=" + liveRoot}
	if ownerOf != "" {
		env = append(env, smbOwnerOfEnv+"="+ownerOf)
	}
	dockerStartHelper(self, mountNetwork(nets), helper, name, mountWorkloadVolume, agentPort, pass, w, specs, env)
	answer("%s", shareReply(helper, pass, plan))
}

// sharePlan is what a workload's share serves: the cluster paths of its file
// mounts, its data volumes, and a note for each one it does not serve.
type sharePlan struct {
	files   []string
	volumes []claimMount // Kubernetes: the claims behind the data volumes
	paths   []string     // Docker: the data volumes' paths, the mounts being built beside
	notes   []string
}

func (p sharePlan) empty() bool { return len(p.files) == 0 && len(p.volumes) == 0 && len(p.paths) == 0 }

// leftOut: p is one of the paths the session leaves out (--no-mount=/a,/b),
// or under one.
func leftOut(p string, leaveOut map[string]bool) bool {
	for d := range leaveOut {
		if p == d || d == "/" || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// planShare decides what the share of the workload w serves. projectable is
// the workload's file mounts (projectableMounts): one the clone cannot carry
// (it would sit on the clone's own /.plug or /mnt/vol) is named in a note
// rather than silently lost. A file mount or a data volume at or under a path
// the session leaves out is not mounted at all (the developer provides it); a ReadWriteOncePod claim cannot be (one pod at a
// time, and the workload is that pod), which is said. modes reads a claim's
// access modes. A path a reply cannot carry as one token is left out, said.
func planShare(w workloadSpec, projectable []string, leaveOut map[string]bool, modes func(claim string) []string) sharePlan {
	var p sharePlan
	carried := map[string]bool{}
	for _, m := range w.mounts {
		mp := path.Clean(asString(asMap(m)["mountPath"]))
		carried[mp] = true
		if leftOut(mp, leaveOut) {
			continue
		}
		if !volumeArgOK(mp) {
			p.notes = append(p.notes, mp+": not served live, its path does not fit the reply")
			continue
		}
		p.files = append(p.files, mp)
	}
	for _, mp := range projectable {
		if !carried[path.Clean(mp)] && !isServiceAccountMount(mp) && !leftOut(path.Clean(mp), leaveOut) {
			p.notes = append(p.notes, mp+": not served live, plug's own clone needs that path")
		}
	}
	rwop := map[string]bool{}
	for _, c := range w.claims {
		switch {
		case leftOut(path.Clean(c.path), leaveOut):
			continue
		case !volumeArgOK(c.path):
			p.notes = append(p.notes, c.path+": not served live, its path does not fit the reply")
			continue
		}
		if _, asked := rwop[c.claim]; !asked {
			rwop[c.claim] = false
			for _, m := range modes(c.claim) {
				if m == "ReadWriteOncePod" {
					rwop[c.claim] = true
				}
			}
		}
		if rwop[c.claim] {
			p.notes = append(p.notes, c.path+": claim "+c.claim+" is ReadWriteOncePod, one pod at a time, so it is not mounted beside the workload")
			continue
		}
		p.volumes = append(p.volumes, c)
	}
	return p
}

// k8sWorkloadSharePod is the session's clone serving the share: every file
// mount of the workload a second time under liveRoot, read-only, every data
// volume of the plan there, as the workload mounts it, and mount-serve on
// liveRoot.
func k8sWorkloadSharePod(ns, helper, name, agentImage, owner, pass string, allow []string, w workloadSpec, plan sharePlan) map[string]any {
	serve := map[string]bool{}
	for _, f := range plan.files {
		serve[f] = true
	}
	var vols, mounts []any
	for _, m := range w.mounts {
		mm := asMap(m)
		mp := path.Clean(asString(mm["mountPath"]))
		if !serve[mp] {
			continue
		}
		cp := map[string]any{}
		for k, x := range mm {
			cp[k] = x
		}
		cp["mountPath"] = liveRoot + mp
		cp["readOnly"] = true
		mounts = append(mounts, cp)
	}
	added := map[string]bool{}
	for _, c := range plan.volumes {
		vname := asString(c.volume["name"])
		if !added[vname] {
			added[vname] = true
			vols = append(vols, c.volume)
		}
		cp := map[string]any{}
		for k, x := range c.mount {
			cp[k] = x
		}
		cp["mountPath"] = liveRoot + path.Clean(c.path)
		mounts = append(mounts, cp)
	}
	env := []string{smbRootEnv + "=" + liveRoot}
	if len(plan.volumes) > 0 {
		env = append(env, smbOwnerOfEnv+"="+liveRoot+path.Clean(plan.volumes[0].path))
	}
	return k8sHelperPod(ns, helper, name, mountWorkloadVolume, agentImage, owner, pass, allow, w, env, vols, mounts)
}

// shareReply is the verb's answer: the notes, then the mounted line with what
// it serves, or "none".
func shareReply(helper, pass string, plan sharePlan) string {
	var b strings.Builder
	for _, n := range plan.notes {
		b.WriteString("# " + n + "\n")
	}
	if plan.empty() {
		b.WriteString("none")
		return b.String()
	}
	b.WriteString(mountReply(helper, pass))
	for _, f := range plan.files {
		b.WriteString(" file=" + f)
	}
	for _, v := range plan.volumes {
		b.WriteString(" volume=" + path.Clean(v.path))
	}
	for _, v := range plan.paths {
		b.WriteString(" volume=" + v)
	}
	return b.String()
}

// k8sMountWorkload starts the share of the workload behind name: its first
// running pod's first container, the one env-of reads. No
// workload behind the name answers "none".
func k8sMountWorkload(ns, name, agentPort, pass string, leaveOut map[string]bool) {
	pods, why := k8sWorkloadPods(ns, name)
	if why != "" {
		// A -s that creates a name has no workload behind it: nothing to
		// serve.
		answer("none")
	}
	wpod := &pods[0]
	for i := range pods {
		if pods[i].Status.Phase == "Running" && len(pods[i].Spec.Containers) > 0 {
			wpod = &pods[i]
			break
		}
	}
	if len(wpod.Spec.Containers) == 0 {
		answer("error: pod %s has no container", wpod.Metadata.Name)
	}
	container := wpod.Spec.Containers[0].Name
	raw, err := k8sRawPod(ns, wpod.Metadata.Name)
	if err != nil {
		answer("error: reading pod %s: %v", wpod.Metadata.Name, err)
	}
	w := workloadSpecOf(raw, container)
	if w.image == "" {
		answer("error: pod %s names no image for its container %s", wpod.Metadata.Name, container)
	}
	plan := planShare(w, projectableMounts(wpod.Spec.Volumes, wpod.Spec.Containers[0].VolumeMounts), leaveOut,
		func(claim string) []string { return k8sClaimModes(ns, claim) })
	if plan.empty() {
		answer("%s", shareReply("", pass, plan))
	}
	image, err := k8sHelperImage()
	if err != nil {
		answer("error: cannot tell the image that brings the workload's share plug's binary: %v", err)
	}
	helper := mountHelperName(name, mountWorkloadVolume, agentPort)
	owner := sessionOwner(k8sSelfIP(), []portPair{{agent: agentPort}})
	body := k8sWorkloadSharePod(ns, helper, name, image, owner, pass, mountAllow(k8sSelfIP()), w, plan)
	if why := k8sStartHelper(ns, helper, owner, body); why != "" {
		answer("error: %s", why)
	}
	if !k8sAwaitHelper(ns, helper) {
		answer("error: the workload's share %s got no address in 30s", helper)
	}
	answer("%s", shareReply(helper, pass, plan))
}
