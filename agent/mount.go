package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The live mount (--mount): a workload's VOLUME - a Docker volume, a bind, a
// PVC - read and written by the developer's own process, at the real path, for
// the length of a session. On Kubernetes a workload's mounted files (Secrets,
// ConfigMaps) are served live too, beside its volumes, by one clone per
// session (mount-workload, mountworkload.go); elsewhere, and where that share
// cannot be had, the projection (files-of) copies them once. This is the data
// itself, live, both ways.
//
// How: the agent starts a HELPER beside the workload - this very image, running
// `plug-agent mount-serve` (mountserve.go) with the volume mounted at /mnt/vol -
// which serves it over SMB behind a credential minted here for this session.
// On Kubernetes the helper is the workload's own image instead, its clone,
// running the same binary brought in by an init container (k8sMountPod).
// The helper is a cluster service like any other: the client reaches it
// through the tunnel it already has (a direct-tcpip channel to the address
// answered below) and mounts it with the SMB client its OS ships with. No new
// channel type, no subsystem, nothing to install on the workstation.
//
// Verbs (over SSH, one line back, like every other verb):
//
//	mount-volume <name> <volume> <agent-port> <password>
//	    start the helper for <volume> of the workload <name>. <volume> is a
//	    volume/PVC name, or the ABSOLUTE PATH it is mounted at in the workload
//	    (what the developer knows). <agent-port> is a forward this session
//	    holds, the proof it is alive - the same evidence a signpost carries.
//	    <password> is the session's SMB secret, minted by the CLIENT: after a
//	    reconnect the forward is on a new port, the helper is re-provisioned
//	    (its label is immutable, as the signpost's is), and the OS's SMB
//	    client reconnects on its own - which only works if the credential is
//	    the same one. Hex, 32 to 64 chars, inside the SSH session.
//	    Answers: mounted host=<name> port=445 share=<s> user=<u> - a NAME the
//	    cluster resolves (the helper's alias, the Swarm service, a Service in
//	    front of the pod), never an address: the client may reach it through
//	    the agent's resolver (macOS, Linux) or through plug's own DNS by name
//	    (Windows, whose SMB client wants port 445 of a name it resolves).
//	unmount-volume <name> <volume> <agent-port>
//	    stop it. "ok" | "error: …"
//	mount-status <name> <volume> <agent-port>
//	    where the helper stands, for the client's progress line and for the
//	    reason when it never answers: "status <state>: <what the orchestrator
//	    says>" - a Swarm task pending on a constrained node, a pod that cannot
//	    pull its image, a container that exited.
//	volumes-of <name>
//	    the paths the workload mounts a DATA volume at (a Docker volume, a
//	    bind, a PVC; never a tmpfs, never /run/secrets, which files-of owns):
//	    "volumes /data /var/lib/pg" - what the client mounts on its own, by
//	    default, so a takeover finds its data without being told where.
//	mount-workload <name> <agent-port> <password> [<path>,…]
//	    Kubernetes: the workload's files and volumes as ONE share
//	    (mountworkload.go). mount-status, unmount-volume take it under the
//	    volume token mountWorkloadVolume.
//
// Lifecycle: the helper carries the same ownership the signpost does
// (sessionOwnerLabel), so the sweep that reaps a crashed session's signpost
// reaps its helpers too, on every backend, and the boot gc likewise. Nothing
// is parked here: mounting a volume changes nothing about the workload.
//
// On Kubernetes the helper pod is pinned to the workload pod's NODE. A
// ReadWriteOnce claim is one NODE at a time, not one pod (that is
// ReadWriteOncePod, refused below), so the helper attaches beside a running
// workload without scaling anything. The helper mounting the PVC is what the
// workload does; normal, not a defect.
//
// The helper has one shape everywhere: no privilege, the workload's own uid
// and gid (helperIDs, read on the workload's process), the server on smbListenPort.
// The client is told 445 all the same: mountHelperPort is the ANNOUNCED port,
// what mountReply carries, because the Windows SMB client wants 445 of a name
// it resolves. The agent dials the listen port itself (mountDialAddr): on
// Docker and Swarm nothing stands in front of the helper, and on Kubernetes
// it goes to the pod, past the Service that maps one port to the other.
const (
	mountLabel       = "plug.mount"        // this container/service/pod IS a live-mount helper
	mountOfLabel     = "plug.mount.of"     // …for this workload name
	mountVolumeLabel = "plug.mount.volume" // …serving this volume
	mountOwnerLabel  = "plug.mount.owner"  // …created by this agent (role, as signpostOwnerLabel)
	mountImageEnv    = "PLUG_MOUNT_IMAGE"  // an embedder's override, as signpostImageEnv
	mountHelperPort  = "445"               // the port the client is told; the helper binds smbListenPort
	mountShare       = "vol"
	mountHelperPfx   = "plug-mnt-" // what every helper's name starts with
)

// mountHelperName is the helper's cluster name: one per (workload, volume,
// SESSION), the session being its liveness port. Per session, not per volume:
// two developers may mount one volume at once (a server takes several
// clients), and a re-provision after a reconnect - a new port - is
// a new helper beside the old one, which the sweep reaps as the old port no
// longer answers. Hashed: a volume name can be sixty characters and a bind is
// a path, neither of which fits a DNS label beside the workload's name. The
// workload's name itself may not fit either, past 45 characters: fitClusterName
// cuts the whole and signs it, and mountOfLabel keeps the name whole.
func mountHelperName(name, volume, agentPort string) string {
	sum := sha256.Sum256([]byte(volume + ":" + agentPort))
	return fitClusterName(mountHelperPfx + name + "-" + hex.EncodeToString(sum[:])[:8])
}

// mountDialPort is the port the agent dials for a destination a client asked
// for: a mount helper's announced port becomes the one it listens on, anything
// else is left alone. A helper is known by its name, the prefix every one of
// them carries.
func mountDialPort(host, port string) string {
	if port == mountHelperPort && strings.HasPrefix(host, mountHelperPfx) {
		return strconv.Itoa(smbListenPort)
	}
	return port
}

// mountDialAddr is the address the agent dials for a destination a client
// asked for. A mount helper on Kubernetes is reached at its POD's address,
// not through its Service: a cluster whose kube-proxy masquerades Service
// traffic (a pod CIDR it does not know as the cluster's) hands the helper a
// connection from the NODE's address, which its source filter refuses, and
// the developer sees an SMB timeout. Pod to pod, the source is the agent's
// own. The Service stays: it is the name the cluster resolves, the one the
// client is given, and what the Windows SMB client asks for on 445. A pod
// that cannot be read is dialled by that name, as before.
func mountDialAddr(host, port string) string {
	if p := mountDialPort(host, port); p != port {
		if k8sAvailable() {
			if ip := k8sHelperPodIP(k8sNamespace(), host); ip != "" {
				return net.JoinHostPort(ip, p)
			}
			return net.JoinHostPort(host, port) // the Service maps 445 to the listen port
		}
		return net.JoinHostPort(host, p)
	}
	return net.JoinHostPort(host, port)
}

// k8sHelperPodIP is a helper pod's address, "" when it has none yet or
// cannot be read.
func k8sHelperPodIP(ns, helper string) string {
	var pod struct {
		Status struct {
			PodIP string `json:"podIP"`
		} `json:"status"`
	}
	if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/"+helper, nil, &pod); err != nil || code != 200 {
		return ""
	}
	return pod.Status.PodIP
}

// helperIDs is who a Docker or Swarm helper runs as: the workload's uid and
// gid, so that what the developer writes is the workload's to read back.
// Either may be unknown; with no uid the helper starts as its image's user
// and mount-serve works the identity out itself (mountserve.go,
// serveIdentity). A Kubernetes helper needs none of it: it is the workload's
// clone, its user included (k8sMountPod).
type helperIDs struct {
	uid, gid       int
	hasUID, hasGID bool
}

// user is the ids in the form Docker's User takes: "uid:gid", "uid", or ""
// for the image's own.
func (i helperIDs) user() string {
	switch {
	case !i.hasUID:
		return ""
	case !i.hasGID:
		return strconv.Itoa(i.uid)
	}
	return strconv.Itoa(i.uid) + ":" + strconv.Itoa(i.gid)
}

// note is the line the helper's log gets when the uid is not the one read on
// the workload's process, "" when it is.
func (i helperIDs) note(read bool) string {
	switch {
	case read:
		return ""
	case i.hasUID:
		return "the workload's process could not be read, so the helper runs as the user its spec declares"
	}
	return "the workload's uid could not be read and its spec declares none, so the helper runs as the image's user"
}

// parseProcStatusIDs reads the real uid and gid out of /proc/<pid>/status: the
// first value of the "Uid:" and "Gid:" lines (real, effective, saved, fs).
// Both or nothing.
func parseProcStatusIDs(status string) (uid, gid int, ok bool) {
	var haveUID, haveGID bool
	for _, line := range strings.Split(status, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n < 0 {
			continue
		}
		switch f[0] {
		case "Uid:":
			uid, haveUID = n, true
		case "Gid:":
			gid, haveGID = n, true
		}
	}
	if !haveUID || !haveGID {
		return 0, 0, false
	}
	return uid, gid, true
}

// procStatusCmd is what the agent runs in the workload to learn its ids, the
// way env-of reads /proc/1/environ.
var procStatusCmd = []string{"cat", "/proc/1/status"}

// declaredIDs reads a declared user ("1000", "1000:1000") when it is numeric.
// A name ("postgres") is only resolvable in the workload's image, so it says
// nothing here; a numeric uid beside a named group keeps the uid.
func declaredIDs(user string) helperIDs {
	u, g, hasGroup := strings.Cut(strings.TrimSpace(user), ":")
	var ids helperIDs
	uid, err := strconv.Atoi(u)
	if err != nil || uid < 0 {
		return ids
	}
	ids.uid, ids.hasUID = uid, true
	if gid, err := strconv.Atoi(g); hasGroup && err == nil && gid >= 0 {
		ids.gid, ids.hasGID = gid, true
	}
	return ids
}

// workloadIDs settles the helper's ids from what could be learnt, best first:
// the workload's own process (status is its /proc/1/status, "" when the exec
// failed: an image without cat, a parked container, a Swarm task on a node the
// manager's socket does not reach), then the user its spec declares. read says
// the first one answered.
func workloadIDs(status string, declared helperIDs) (ids helperIDs, read bool) {
	if uid, gid, ok := parseProcStatusIDs(status); ok {
		return helperIDs{uid: uid, gid: gid, hasUID: true, hasGID: true}, true
	}
	return declared, false
}

// mountImage is the image the helper runs (on Kubernetes, the image its init
// container brings the binary from): the agent's own, since the server is in
// plug-agent, unless an embedder says otherwise (the same reasoning as
// signpostImage, and the same shape).
// publishedImage is where plug publishes its image, the one every plug pod
// can take the agent's binary from.
const publishedImage = "docker.io/softwarity/plug"

// k8sHelperImage is the image a plug pod on Kubernetes takes plug's binary
// from (the init container's copy-self, a volume's helper): the embedder's
// PLUG_MOUNT_IMAGE when it names one; else the agent's own image, read off its
// Deployment (app=plug); else the image plug published for this agent's
// release. The last one is what an agent embedded in a gateway gets: the
// gateway's Deployment is its own, neither labelled app=plug nor running
// plug's image, and the agent in it is a release's code ("2.34.0-hosted" is
// 2.34.0's). Only a build that is no release (dev+…) and no Deployment to
// read leaves nothing, and the error says which knob names one.
func k8sHelperImage() (string, error) {
	if img := strings.TrimSpace(os.Getenv(mountImageEnv)); img != "" {
		return img, nil
	}
	_, _, img, _, err := k8sAgentDeployment()
	if img != "" {
		return img, nil
	}
	if tag := releaseTag(localVersion()); tag != "" {
		return publishedImage + ":" + tag, nil
	}
	why := "no Deployment labelled app=plug in namespace " + k8sNamespace() + " runs a plug image"
	if err != nil {
		why = "the agent's Deployment cannot be read (" + err.Error() + ")"
	}
	return "", fmt.Errorf("%s, and this agent (%s) is not a published release: name the image with %s", why, localVersion(), mountImageEnv)
}

// releaseTag is the published tag of a release version, the flavour suffix
// dropped ("2.34.0-hosted" → "2.34.0"); "" for anything else.
func releaseTag(v string) string {
	v = strings.TrimSuffix(v, "-hosted")
	if releaseVersionRe.MatchString(v) {
		return v
	}
	return ""
}

var releaseVersionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func mountImage(self string) string {
	if img := strings.TrimSpace(os.Getenv(mountImageEnv)); img != "" {
		return img
	}
	return self
}

// mountUser is the one SMB account a helper serves, its own: plug- and eight
// hex digits drawn from the mount's password, which every mount mints anew.
// Not one name for all: macOS keeps one SMB session per server and user, and
// every mount is reached at 127.0.0.1 through its forward, so a second mount
// as the same user presented the first one's credentials and was refused
// (Authentication error) for as long as the first stayed mounted. Derived, so
// the verb still validates only the password. passArgOK is that password's
// shape: hex, so it is one token and carries nothing a shell or a label would
// read.
func mountUser(pass string) string {
	sum := sha256.Sum256([]byte("plug mount user " + pass))
	return "plug-" + hex.EncodeToString(sum[:4])
}

func passArgOK(p string) bool {
	if len(p) < 32 || len(p) > 64 {
		return false
	}
	for _, c := range p {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// mountReply is the one line the client parses. Space-separated key=value,
// like `info`: every value here is a token without spaces (an address, a
// port, a share name, hex).
func mountReply(host, pass string) string {
	return fmt.Sprintf("mounted host=%s port=%s share=%s user=%s", host, mountHelperPort, mountShare, mountUser(pass))
}

// volumeArgOK is what <volume> may be: a volume/PVC name (the DNS-ish shape
// both Docker and Kubernetes accept, up to 63 chars, letters/digits/-/_/.) or
// an absolute path. Anything else is refused before it reaches an API.
func volumeArgOK(v string) bool {
	if strings.HasPrefix(v, "/") {
		return len(v) > 1 && len(v) <= 255 && !strings.Contains(v, "..") && !strings.ContainsAny(v, " \t\n")
	}
	if len(v) == 0 || len(v) > 63 {
		return false
	}
	for i, c := range v {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
		if !ok || i == 0 && (c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func doMountVolume(cmd []string) {
	if len(cmd) != 5 || !nameRe.MatchString(cmd[1]) || !volumeArgOK(cmd[2]) || !passArgOK(cmd[4]) {
		answer("error: usage: mount-volume <name> <volume-or-path> <agent-port> <password>")
	}
	if !portArgOK(cmd[3]) {
		answer("error: %q is not a valid port", cmd[3])
	}
	mountVolume(cmd[1], cmd[2], cmd[3], cmd[4])
}

func doMountStatus(cmd []string) {
	if len(cmd) != 4 || !nameRe.MatchString(cmd[1]) || !volumeArgOK(cmd[2]) {
		answer("error: usage: mount-status <name> <volume-or-path> <agent-port>")
	}
	if !portArgOK(cmd[3]) {
		answer("error: %q is not a valid port", cmd[3])
	}
	answer("%s", mountStatus(mountHelperName(cmd[1], cmd[2], cmd[3])))
}

// mountStatus is the helper's state as its orchestrator reports it, one
// line: "status <state>: <message>". The message is the orchestrator's own
// words - "no suitable node (scheduling constraints not satisfied on 2
// nodes)", "ImagePullBackOff" - which is what a developer needs to read when
// a mount is slow or never comes.
//
// A running helper is asked, too, whether its source filter turned a
// connection away: "status refused: <address>, while only <addresses> may
// connect", the one failure a running helper can have that the orchestrator
// knows nothing of. A Swarm helper is not asked: its task may run on another
// node, where this agent has no exec.
func mountStatus(helper string) string {
	switch {
	case k8sAvailable():
		ns := k8sNamespace()
		state, msg := k8sMountStatus(ns, helper)
		if state == "running" {
			if r := helperRefusal(helperBinary, func(argv ...string) ([]byte, error) {
				out, _, err := k8sExecOutput(ns, helper, "mount", argv...)
				return out, err
			}); r != "" {
				return statusLine("refused", r)
			}
		}
		return statusLine(state, msg)
	case dockerAvailable():
		if swarmManager() {
			if code, _ := dockerAPI("GET", "/services/"+helper, nil, nil); code == 200 {
				return statusLine(swarmMountStatus(helper))
			}
		}
		state, msg := dockerMountStatus(helper)
		if state == "running" {
			if r := helperRefusal(agentBinary, func(argv ...string) ([]byte, error) { return dockerExec(helper, argv) }); r != "" {
				return statusLine("refused", r)
			}
		}
		return statusLine(state, msg)
	}
	return "status unknown: no orchestrator"
}

// helperRefusal is what the helper says it refused (printRefusal), worded:
// "" when it refused nothing or could not be asked. binary is where the agent
// binary is in the helper: the agent's image on Docker, /.plug in a
// Kubernetes clone.
func helperRefusal(binary string, run execFunc) string {
	out, err := run(binary, "mount-refused")
	f := strings.Fields(string(out))
	if err != nil || len(f) < 2 {
		return "" // nothing refused, or no filter to refuse with
	}
	return f[0] + ", while only " + strings.Join(f[1:], ", ") + " may connect"
}

func statusLine(state, msg string) string {
	if msg == "" {
		return "status " + state
	}
	return "status " + state + ": " + msg
}

func dockerMountStatus(helper string) (string, string) {
	var insp struct {
		State struct {
			Status   string `json:"Status"`
			Error    string `json:"Error"`
			ExitCode int    `json:"ExitCode"`
		} `json:"State"`
	}
	if code, err := dockerAPI("GET", "/containers/"+helper+"/json", nil, &insp); err != nil || code != 200 {
		return "absent", "no such container"
	}
	msg := insp.State.Error
	if insp.State.Status == "exited" && msg == "" {
		msg = fmt.Sprintf("exit code %d (docker logs %s)", insp.State.ExitCode, helper)
	}
	return insp.State.Status, msg
}

func swarmMountStatus(helper string) (string, string) {
	var tasks []struct {
		CreatedAt string `json:"CreatedAt"`
		Status    struct {
			State   string `json:"State"`
			Message string `json:"Message"`
			Err     string `json:"Err"`
		} `json:"Status"`
	}
	if _, err := dockerAPI("GET", "/tasks?filters="+dockerFilters(map[string][]string{"service": {helper}}), nil, &tasks); err != nil || len(tasks) == 0 {
		return "pending", "no task yet"
	}
	latest := tasks[0]
	for _, t := range tasks[1:] {
		if t.CreatedAt > latest.CreatedAt {
			latest = t
		}
	}
	msg := latest.Status.Err
	if msg == "" && latest.Status.State != "running" {
		msg = latest.Status.Message
	}
	return latest.Status.State, msg
}

func k8sMountStatus(ns, helper string) (string, string) {
	var pod struct {
		Status struct {
			Phase      string `json:"phase"`
			Conditions []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"conditions"`
			InitContainerStatuses []k8sContainerState `json:"initContainerStatuses"`
			ContainerStatuses     []struct {
				State struct {
					Waiting *struct {
						Reason  string `json:"reason"`
						Message string `json:"message"`
					} `json:"waiting"`
					Terminated *struct {
						Reason   string `json:"reason"`
						ExitCode int    `json:"exitCode"`
					} `json:"terminated"`
				} `json:"state"`
			} `json:"containerStatuses"`
		} `json:"status"`
	}
	if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/"+helper, nil, &pod); err != nil || code != 200 {
		return "absent", "no such pod"
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == "PodScheduled" && c.Status != "True" {
			return "pending", strings.TrimSpace(c.Reason + " " + c.Message)
		}
	}
	// The init container first: while it waits or after it failed, the
	// server's container only says PodInitializing.
	for _, c := range pod.Status.InitContainerStatuses {
		if w := c.State.Waiting; w != nil {
			return strings.ToLower(pod.Status.Phase), strings.TrimSpace("init container " + c.Name + ": " + w.Reason + " " + w.Message)
		}
		if t := c.State.Terminated; t != nil && t.ExitCode != 0 {
			return strings.ToLower(pod.Status.Phase), strings.TrimSpace(fmt.Sprintf("init container %s: %s, exit code %d %s", c.Name, t.Reason, t.ExitCode, t.Message))
		}
	}
	for _, c := range pod.Status.ContainerStatuses {
		if w := c.State.Waiting; w != nil {
			return strings.ToLower(pod.Status.Phase), strings.TrimSpace(w.Reason + " " + w.Message)
		}
		if t := c.State.Terminated; t != nil {
			return strings.ToLower(pod.Status.Phase), fmt.Sprintf("%s, exit code %d (kubectl logs %s)", t.Reason, t.ExitCode, helper)
		}
	}
	return strings.ToLower(pod.Status.Phase), ""
}

func doVolumesOf(cmd []string) {
	if len(cmd) != 2 || !nameRe.MatchString(cmd[1]) {
		answer("error: usage: volumes-of <name>")
	}
	answer("%s", volumesReply(volumesOf(cmd[1])))
}

// volumesReply is the one line: "volumes" then the paths, space-separated
// (a path with a space in it is refused at mount time anyway, volumeArgOK).
func volumesReply(paths []string) string {
	if len(paths) == 0 {
		return "volumes"
	}
	return "volumes " + strings.Join(paths, " ")
}

// volumesOf lists the workload's data-volume mount paths on whichever backend
// answers here. Unknown workload or no orchestrator: nothing, and that is the
// honest answer (the client says it mounted nothing).
func volumesOf(name string) []string {
	switch {
	case k8sAvailable():
		return k8sWorkloadVolumePaths(k8sNamespace(), name)
	case dockerAvailable():
		self, err := dockerSelf()
		if err != nil {
			return nil
		}
		if self.service != "" && swarmManager() {
			w, _ := swarmWorkloadMounts(name, self)
			return dataVolumePaths(w.mounts)
		}
		w, _ := dockerWorkloadMounts(name, self)
		return dataVolumePaths(w.mounts)
	}
	return nil
}

// dataVolumePaths keeps what is a data volume: not a tmpfs, not the secrets
// mount (files-of projects that, once, as files), not a bind the helper would
// refuse anyway (mountRefused: the client mounts this list unasked, and a
// refusal on every takeover is noise), sorted for a stable line.
func dataVolumePaths(mounts []dockerMount) []string {
	var out []string
	for i := range mounts {
		m := mounts[i]
		if m.Type == "tmpfs" || m.Destination == secretsMount || strings.HasPrefix(m.Destination, secretsMount+"/") {
			continue
		}
		if mountRefused(&mounts[i]) != "" {
			continue
		}
		if volumeArgOK(m.Destination) {
			out = append(out, m.Destination)
		}
	}
	sort.Strings(out)
	return out
}

func doUnmountVolume(cmd []string) {
	if len(cmd) != 4 || !nameRe.MatchString(cmd[1]) || !volumeArgOK(cmd[2]) {
		answer("error: usage: unmount-volume <name> <volume-or-path> <agent-port>")
	}
	if !portArgOK(cmd[3]) {
		answer("error: %q is not a valid port", cmd[3])
	}
	unmountVolume(cmd[1], cmd[2], cmd[3])
}

func mountVolume(name, volume, agentPort, pass string) {
	switch {
	case k8sAvailable():
		k8sMountVolume(k8sNamespace(), name, volume, agentPort, pass)
	case dockerAvailable():
		self, err := dockerSelf()
		if err != nil {
			answer("error: cannot identify this agent: %v", err)
		}
		if self.service != "" && swarmManager() {
			swarmMountVolume(name, volume, agentPort, pass, self)
		}
		dockerMountVolume(name, volume, agentPort, pass, self)
	}
	answer("error: this agent has no orchestrator access, so it cannot start a mount helper")
}

func unmountVolume(name, volume, agentPort string) {
	helper := mountHelperName(name, volume, agentPort)
	switch {
	case k8sAvailable():
		if err := k8sUnmountVolume(k8sNamespace(), helper); err != nil {
			answer("error: %v", err)
		}
	case dockerAvailable():
		if err := dockerUnmountVolume(helper); err != nil {
			answer("error: %v", err)
		}
	}
	answer("ok")
}

// ── Docker (Compose, plain) ──────────────────────────────────────────────────

// dockerMount is one mount of a container as `inspect` reports it.
type dockerMount struct {
	Type        string `json:"Type"` // volume | bind | tmpfs
	Name        string `json:"Name"` // the volume's name, for Type volume
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
}

// pickDockerMount resolves what the developer asked for against what the
// workload actually mounts: by the path inside the container, or by the
// volume's name. A tmpfs has nothing behind it to serve. Returns the mount and
// "" on success, or nil and the list of what WAS there, for the refusal.
func pickDockerMount(want string, mounts []dockerMount) (*dockerMount, string) {
	var have []string
	for i := range mounts {
		m := &mounts[i]
		if m.Type == "tmpfs" {
			continue
		}
		label := m.Destination
		if m.Type == "volume" {
			label += " (volume " + m.Name + ")"
		} else {
			label += " (bind " + m.Source + ")"
		}
		have = append(have, label)
		if want == m.Destination || (m.Type == "volume" && want == m.Name) {
			return m, ""
		}
	}
	if len(have) == 0 {
		return nil, "it mounts nothing"
	}
	return nil, "it mounts: " + strings.Join(have, ", ")
}

// dockerWorkload is what the mount reads of a container: what it mounts, and
// the id and declared user the helper's ids are worked out from.
type dockerWorkload struct {
	id, user string
	mounts   []dockerMount
}

// dockerWorkloadMounts finds the workload through the same candidates env-of
// uses: the parking receipt (a parked, stopped container still reports its
// mounts) or a running owner on a network the agent shares.
func dockerWorkloadMounts(name string, self selfInfo) (dockerWorkload, bool) {
	for _, id := range dockerNameCandidates(name, self) {
		var insp struct {
			ID     string `json:"Id"`
			Config struct {
				User string `json:"User"`
			} `json:"Config"`
			Mounts []dockerMount `json:"Mounts"`
		}
		if code, err := dockerAPI("GET", "/containers/"+id+"/json", nil, &insp); err == nil && code == 200 {
			return dockerWorkload{id: id, user: insp.Config.User, mounts: insp.Mounts}, true
		}
	}
	return dockerWorkload{}, false
}

// dockerProcStatus is /proc/1/status of the first of these containers that
// answers an exec, "" when none does.
func dockerProcStatus(containers ...string) string {
	for _, id := range containers {
		if out, err := dockerExec(id, procStatusCmd); err == nil && len(out) > 0 {
			return string(out)
		}
	}
	return ""
}

// hostSystemDirs are the parts of the HOST a bind mount must not hand out.
// The helper serves what it is given read-write, as whoever the workload runs
// as, root included (mountserve.go), so a bind of /etc or / would be the host's
// configuration, its device nodes or the daemon's own storage, writable by
// whoever reaches the agent. A project directory bind-mounted under Compose
// (a developer's code, a data directory under /srv or /home) is the legitimate
// case, and stays.
var hostSystemDirs = []string{
	"/etc", "/var/run", "/run", "/proc", "/sys", "/dev", "/boot", "/root",
	"/usr", "/bin", "/sbin", "/lib", "/lib64", "/var/lib/docker",
}

// bindSourceRefused says why a bind's host source may not be served, or ""
// when it may: the root of the host, or anything at or under a system
// directory. Compared on the cleaned path, so /etc/../etc and /etc/ are /etc.
// Pure, so the boundary is testable without a daemon.
func bindSourceRefused(src string) string {
	p := path.Clean(src)
	if p == "/" || p == "." || !strings.HasPrefix(p, "/") {
		return "it is the host's root filesystem"
	}
	for _, dir := range hostSystemDirs {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return "it is under " + dir + ", a host system directory"
		}
	}
	return ""
}

// mountRefused says why a resolved mount cannot be served by a helper, or "":
// a bind is checked against the host (bindSourceRefused); a named volume is
// the daemon's own storage and is always fine.
func mountRefused(m *dockerMount) string {
	if m.Type != "bind" {
		return ""
	}
	if why := bindSourceRefused(m.Source); why != "" {
		return fmt.Sprintf("the bind %s cannot be served: %s", m.Source, why)
	}
	return ""
}

// mountSpec is the HostConfig.Mounts entry (container) or ContainerSpec.Mounts
// entry (service) that puts the volume at /mnt/vol - the same shape for both.
func mountSpec(m *dockerMount) map[string]any {
	spec := map[string]any{"Target": mountVolumePath, "Type": m.Type}
	if m.Type == "volume" {
		spec["Source"] = m.Name
	} else {
		spec["Source"] = m.Source
	}
	return spec
}

// mountNetwork is the ONE network the helper joins: any network the agent is
// on will do, since the helper only has to be reachable from the agent, and
// the agent's resolver answers an alias on every network the agent is attached
// to (Docker's embedded DNS looks the name up across all of them). Joining the
// others as well put the helper beside every workload of the stack, which is
// exactly where it does not belong. The first by name: the agent's network
// list comes out of a map, and the choice has to be the same at every
// re-provision of the same session.
func mountNetwork(nets []string) string {
	sorted := append([]string(nil), nets...)
	sort.Strings(sorted)
	return sorted[0]
}

func dockerMountVolume(name, volume, agentPort, pass string, self selfInfo) {
	nets := self.attachableNets()
	if len(nets) == 0 {
		answer("error: the agent is on no network a mount helper can join — put it on the " +
			"application network (an attachable overlay, or the Compose network your services share)")
	}
	network := mountNetwork(nets)
	w, found := dockerWorkloadMounts(name, self)
	if !found {
		answer("error: no container answers to %q here, so there is no volume to mount", name)
	}
	m, why := pickDockerMount(volume, w.mounts)
	if m == nil {
		answer("error: %q has no volume %q — %s", name, volume, why)
	}
	if why := mountRefused(m); why != "" {
		answer("error: %s", why)
	}
	helper := mountHelperName(name, volume, agentPort)
	dockerStartHelper(self, network, helper, name, volume, agentPort, pass, w, []map[string]any{mountSpec(m)}, nil)
	// Its name: an alias on the one network it shares with the agent, which
	// the embedded DNS answers - the same footing as a signpost's alias.
	answer("%s", mountReply(helper, pass))
}

// dockerStartHelper creates and starts the helper container that serves
// mounts for the workload w, a volume's or a workload's share alike, or
// answers why it could not. extraEnv is added to the server's environment.
func dockerStartHelper(self selfInfo, network, helper, name, volume, agentPort, pass string, w dockerWorkload, mounts []map[string]any, extraEnv []string) {
	// A helper already under this name is this same session's earlier try
	// (the name carries the port): replace it, credential and all.
	if code, err := dockerAPI("GET", "/containers/"+helper+"/json", nil, nil); err == nil && code == 200 {
		_, _ = dockerAPI("DELETE", "/containers/"+helper+"?force=1", nil, nil)
	}
	ids, read := workloadIDs(dockerProcStatus(w.id), declaredIDs(w.user))
	body := map[string]any{
		"Image":      mountImage(self.image),
		"Entrypoint": []string{"/usr/local/bin/plug-agent", "mount-serve"},
		// The workload's uid and gid; "" leaves the image's user in place.
		"User": ids.user(),
		"Env":  append(mountEnv(mountUser(pass), pass, "", mountAllow(self.addrs()...), ids.note(read)), extraEnv...),
		"Labels": map[string]string{
			mountLabel:        "1",
			mountOfLabel:      name,
			mountVolumeLabel:  volume,
			mountOwnerLabel:   self.owner(),
			sessionOwnerLabel: sessionOwner(self.relayTarget(), []portPair{{agent: agentPort}}),
		},
		"HostConfig": map[string]any{
			"NetworkMode":   network,
			"Mounts":        mounts,
			"RestartPolicy": map[string]any{"Name": "unless-stopped"},
		},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{
			network: map[string]any{"Aliases": []string{helper}},
		}},
	}
	if _, step, _, err := createAttachedContainer(helper, body, nil, nil); err != nil {
		if step == stepCreate {
			answer("error: creating the mount helper for %s of %q: %v", volume, name, err)
		}
		answer("error: starting the mount helper: %v", err)
	}
}

// mountEnv is the helper's environment: the account, the share, the addresses
// it may be reached from (mountAllow), and the password, by one of two routes.
//
// pass puts the password in the environment itself. That is the route on
// plain Docker and Compose, where a secret would need the Swarm store the
// daemon does not have, and on Kubernetes, where a Secret object would need a
// verb (secrets: create, delete) the RBAC in deploy/plug-k8s.yaml does not
// grant: asking every cluster to re-apply the manifest for this is a cost the
// developer experience does not pay. There the password is readable by whoever
// can inspect the helper, which is whoever can read the workload's own
// environment: no new audience. passFile names a file the orchestrator mounts
// instead (a Swarm secret), and the environment then carries only its path.
// note is one line for the helper's log, "" for none.
func mountEnv(user, pass, passFile string, allow []string, note string) []string {
	env := []string{smbUserEnv + "=" + user, smbShareEnv + "=" + mountShare}
	if passFile != "" {
		env = append(env, smbPassFileEnv+"="+passFile)
	} else {
		env = append(env, smbPassEnv+"="+pass)
	}
	env = append(env, smbAllowEnv+"="+strings.Join(allow, " "))
	if note != "" {
		env = append(env, smbNoteEnv+"="+note)
	}
	return env
}

// mountAllowEnv is an operator's word on who may reach the helper, beside what
// the agent works out for itself: addresses or subnets to ADD (a network
// between the agent and the helper that rewrites the source address, which a
// failed mount names: see helperRefusal), or "any" to set no filter at all.
// Nothing in the standard manifests sets it.
const mountAllowEnv = "PLUG_MOUNT_ALLOW"

// mountAllow is the list the helper's `hosts allow` is built from: every
// address this agent can connect FROM, since the helper only ever hears from
// the agent (see allowPrefixes). The agent's own interfaces are the ground truth: the
// kernel picks the source of a connection among them, whichever network the
// helper is reached on. extra is what the orchestrator says on top (the pod
// address on Kubernetes, the per-network addresses Docker reports), which can
// only widen the list, never narrow it. Loopback and link-local are left out:
// no connection to another container carries them. Empty when nothing is
// known, which the helper takes as "no filter".
func mountAllow(extra ...string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(ip net.IP) {
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return
		}
		if s := ip.String(); !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				add(n.IP)
			}
		}
	}
	for _, e := range extra {
		add(net.ParseIP(strings.TrimSpace(e)))
	}
	for _, e := range strings.Fields(os.Getenv(mountAllowEnv)) {
		if e == "any" {
			return nil
		}
		if !seen[e] {
			seen[e] = true
			out = append(out, e) // an address or a subnet, as the helper takes it
		}
	}
	sort.Strings(out)
	return out
}

// dockerUnmountVolume removes the helper in whichever shape it has: a container
// (Compose, plain) or, on a manager, a service (Swarm). Absent is fine: the
// sweep may have been first, or the session never got as far as creating it.
func dockerUnmountVolume(helper string) error {
	if code, err := dockerAPI("DELETE", "/containers/"+helper+"?force=1", nil, nil); err != nil && code != 404 {
		return fmt.Errorf("removing the mount helper %s: %v", helper, err)
	}
	if swarmManager() {
		if code, err := dockerAPI("DELETE", "/services/"+helper, nil, nil); err != nil && code != 404 {
			return fmt.Errorf("removing the mount helper service %s: %v", helper, err)
		}
		swarmDropMountSecret(helper)
	}
	return nil
}

// ── Swarm ────────────────────────────────────────────────────────────────────

// swarmWorkload is what the mount reads of a service: its declared mounts,
// user and image, the node its task last ran on, and the containers of its
// running tasks, where the workload's ids can be read.
type swarmWorkload struct {
	mounts            []dockerMount
	node, user, image string
	containers        []string
}

// swarmWorkloadMounts reads the service's declared mounts, and the node its
// task last ran on - a local volume lives on ONE node, so the helper must be
// placed there to see it. The node is best-effort: a service scaled to 0 (a
// parked one) keeps its shut-down tasks listed for a while, with their NodeID.
func swarmWorkloadMounts(name string, self selfInfo) (w swarmWorkload, found bool) {
	own := swarmWorkloadOwner(name, self)
	if own == nil {
		return w, false
	}
	var svc struct {
		Spec struct {
			TaskTemplate struct {
				ContainerSpec struct {
					User   string `json:"User"`
					Image  string `json:"Image"`
					Mounts []struct {
						Type   string `json:"Type"`
						Source string `json:"Source"`
						Target string `json:"Target"`
					} `json:"Mounts"`
				} `json:"ContainerSpec"`
			} `json:"TaskTemplate"`
		} `json:"Spec"`
	}
	if code, err := dockerAPI("GET", "/services/"+own.id, nil, &svc); err != nil || code != 200 {
		return w, false
	}
	w.user = svc.Spec.TaskTemplate.ContainerSpec.User
	w.image = svc.Spec.TaskTemplate.ContainerSpec.Image
	for _, m := range svc.Spec.TaskTemplate.ContainerSpec.Mounts {
		dm := dockerMount{Type: m.Type, Source: m.Source, Destination: m.Target}
		if m.Type == "volume" {
			dm.Name = m.Source
		}
		w.mounts = append(w.mounts, dm)
	}
	var tasks []struct {
		NodeID    string `json:"NodeID"`
		CreatedAt string `json:"CreatedAt"`
		Status    struct {
			State           string `json:"State"`
			ContainerStatus struct {
				ContainerID string `json:"ContainerID"`
			} `json:"ContainerStatus"`
		} `json:"Status"`
	}
	if _, err := dockerAPI("GET", "/tasks?filters="+dockerFilters(map[string][]string{"service": {own.id}}), nil, &tasks); err == nil {
		latest := ""
		for _, t := range tasks {
			if t.NodeID != "" && t.CreatedAt > latest {
				latest, w.node = t.CreatedAt, t.NodeID
			}
			if id := t.Status.ContainerStatus.ContainerID; id != "" && t.Status.State == "running" {
				w.containers = append(w.containers, id)
			}
		}
	}
	return w, true
}

func swarmMountVolume(name, volume, agentPort, pass string, self selfInfo) {
	nets := self.overlayNets()
	if len(nets) == 0 {
		answer("error: the agent is on no overlay network — attach it to the overlay your services use")
	}
	w, found := swarmWorkloadMounts(name, self)
	if !found {
		answer("error: no service answers to %q here, so there is no volume to mount", name)
	}
	m, why := pickDockerMount(volume, w.mounts)
	if m == nil {
		answer("error: %q has no volume %q — %s", name, volume, why)
	}
	if why := mountRefused(m); why != "" {
		answer("error: %s", why)
	}
	helper := mountHelperName(name, volume, agentPort)
	swarmStartHelper(self, mountNetwork(nets), helper, name, volume, agentPort, pass, w, []map[string]any{mountSpec(m)}, nil, nil, nil)
	// The service name: the overlay's embedded DNS answers it with the VIP, and
	// the client's dial goes through this agent's resolver on that overlay.
	answer("%s", mountReply(helper, pass))
}

// swarmStartHelper creates the helper service that serves mounts for the
// workload w, a volume's or a workload's share alike, or answers why it could
// not. secrets and configs are the workload's own to carry beside the
// password's (a share), extraEnv is added to the server's environment.
func swarmStartHelper(self selfInfo, network, helper, name, volume, agentPort, pass string, w swarmWorkload, mounts []map[string]any, secrets, configs []any, extraEnv []string) {
	labels := map[string]string{
		mountLabel:        "1",
		mountOfLabel:      name,
		mountVolumeLabel:  volume,
		mountOwnerLabel:   self.owner(),
		sessionOwnerLabel: sessionOwner(self.relayTarget(), []portPair{{agent: agentPort}}),
	}
	var sp struct {
		ID string `json:"ID"`
	}
	if code, err := dockerAPI("GET", "/services/"+helper, nil, &sp); err == nil && code == 200 {
		_, _ = dockerAPI("DELETE", "/services/"+sp.ID, nil, nil) // this session's earlier try
	}
	// The password rides a Swarm secret, created with the helper and dropped
	// with it, mounted at /run/secrets/<helper>; the service's Env then carries
	// only that path, so `docker service inspect` shows no credential. An
	// earlier try's secret of this name goes first: its service is gone, which
	// frees the name. Should the secret fail to come (a store that will not
	// take it, a name still held by a service being torn down), the password
	// takes the environment as it does on plain Docker: a mount that works
	// outranks a secret, and the helper's log says which route it got.
	swarmDropMountSecret(helper)
	container := map[string]any{
		"Image":   pinnedImage(mountImage(self.image)),
		"Command": []string{"/usr/local/bin/plug-agent", "mount-serve"},
		"Mounts":  mounts,
	}
	// The workload's ids, read in a task of it: only one on a node this
	// manager's socket reaches answers, and the declared user stands in for
	// the others, the image's when the spec declares none (swarmDeclaredIDs).
	status := dockerProcStatus(w.containers...)
	ids, read := workloadIDs(status, swarmDeclaredIDs(w, status))
	if u := ids.user(); u != "" {
		container["User"] = u
	}
	// The secret's file belongs to whoever the helper runs as, who is the only
	// one to read it: root when the uid is unknown, since mount-serve reads
	// the password before it takes another identity.
	fileUID, fileGID := "0", "0"
	if ids.hasUID {
		fileUID = strconv.Itoa(ids.uid)
	}
	if ids.hasGID {
		fileGID = strconv.Itoa(ids.gid)
	}
	allow := mountAllow(self.addrs()...)
	if secretID, err := swarmMountSecret(helper, pass, labels); err == nil {
		container["Env"] = append(mountEnv(mountUser(pass), "", secretsMount+"/"+helper, allow, ids.note(read)), extraEnv...)
		container["Secrets"] = append([]any{map[string]any{
			"File":       map[string]any{"Name": helper, "UID": fileUID, "GID": fileGID, "Mode": 0o400},
			"SecretID":   secretID,
			"SecretName": helper,
		}}, secrets...)
	} else {
		note := "the Swarm secret could not be created (" + err.Error() + "), so the password came through the environment"
		if n := ids.note(read); n != "" {
			note += "; " + n
		}
		container["Env"] = append(mountEnv(mountUser(pass), pass, "", allow, note), extraEnv...)
		if len(secrets) > 0 {
			container["Secrets"] = secrets
		}
	}
	if len(configs) > 0 {
		container["Configs"] = configs
	}
	task := map[string]any{
		"ContainerSpec": container,
		// One overlay, the first by name: the one the agent shares with it,
		// which is all the helper needs (mountNetwork).
		"Networks":      []map[string]any{{"Target": network, "Aliases": []string{helper}}},
		"RestartPolicy": map[string]any{"Condition": "any"},
	}
	if w.node != "" {
		task["Placement"] = map[string]any{"Constraints": []string{"node.id==" + w.node}}
	}
	spec := map[string]any{
		"Name":         helper,
		"Labels":       labels,
		"TaskTemplate": task,
		"Mode":         map[string]any{"Replicated": map[string]any{"Replicas": 1}},
		// No virtual IP: the name resolves to the task itself. Through a VIP,
		// Swarm's load balancer rewrites the source of every connection to
		// the network's own endpoint address (the lb sandbox), so the helper
		// saw 10.0.x.4 where it expected the agent and its `hosts allow`
		// refused the agent (measured on a single-node Swarm). Dialled
		// directly, the connection carries the agent's task address, which is
		// what the filter was built from; and a stranger dialling the task
		// shows its own address, where the lb address would have vouched for
		// every container on the network.
		"EndpointSpec": map[string]any{"Mode": "dnsrr"},
	}
	if _, err := dockerAPI("POST", "/services/create", spec, nil); err != nil {
		swarmDropMountSecret(helper)
		answer("error: creating the mount helper service for %s of %q: %v", volume, name, err)
	}
}

// swarmMountSecret creates the secret carrying one helper's password, under
// the helper's own name (secrets have a namespace of their own, so it cannot
// collide with the service) and the helper's labels, so the sweep that reaps
// a dead session's helper finds its secret by the same filter. The Swarm API
// wants the bytes base64-encoded.
func swarmMountSecret(helper, pass string, labels map[string]string) (string, error) {
	var created struct {
		ID string `json:"ID"`
	}
	body := map[string]any{
		"Name":   helper,
		"Labels": labels,
		"Data":   base64.StdEncoding.EncodeToString([]byte(pass)),
	}
	if _, err := dockerAPI("POST", "/secrets/create", body, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", fmt.Errorf("the secret store answered without an id")
	}
	return created.ID, nil
}

// swarmDropMountSecret removes a helper's secret, if any. Best effort: absent
// is the common case (a Compose helper, a session that never got a secret),
// and a secret still held by a service being torn down is the sweep's to
// take on its next pass.
func swarmDropMountSecret(helper string) {
	_, _ = dockerAPI("DELETE", "/secrets/"+helper, nil, nil)
}

// ── Kubernetes ───────────────────────────────────────────────────────────────

// pickClaim resolves <volume> against a pod's PVC-backed mounts: by mount
// path, or by claim name. Returns the claim name and "", or "" and what was
// there, for the refusal.
func pickClaim(want string, vols []k8sVolume, mounts []k8sMount) (string, string) {
	claimOf := map[string]string{}
	for _, v := range vols {
		if v.PVC != nil && v.PVC.ClaimName != "" {
			claimOf[v.Name] = v.PVC.ClaimName
		}
	}
	var have []string
	for _, m := range mounts {
		c, ok := claimOf[m.Name]
		if !ok {
			continue
		}
		have = append(have, m.MountPath+" (pvc "+c+")")
		if want == m.MountPath || want == c {
			return c, ""
		}
	}
	if len(have) == 0 {
		return "", "it mounts no PersistentVolumeClaim"
	}
	return "", "it mounts: " + strings.Join(have, ", ")
}

// k8sWorkloadVolumePaths lists the PVC-backed mount paths of the pod behind
// <name>: the same lookup as k8sWorkloadClaim, keeping every claim.
func k8sWorkloadVolumePaths(ns, name string) []string {
	pods, _ := k8sWorkloadPods(ns, name)
	var out []string
	for _, p := range pods {
		claimOf := map[string]bool{}
		for _, v := range p.Spec.Volumes {
			if v.PVC != nil && v.PVC.ClaimName != "" {
				claimOf[v.Name] = true
			}
		}
		for _, c := range p.Spec.Containers {
			for _, m := range c.VolumeMounts {
				if claimOf[m.Name] && volumeArgOK(m.MountPath) {
					out = append(out, m.MountPath)
				}
			}
		}
		if len(out) > 0 {
			break // one pod is the workload's shape; replicas repeat it
		}
	}
	sort.Strings(out)
	return out
}

// k8sWorkloadPods finds the pods behind <name>, the route every reader of a
// workload takes (env-of, files-of, the mounts): the Service's selector, or
// the receipt's when the Service is parked. The second value says why there
// are none.
func k8sWorkloadPods(ns, name string) ([]k8sWorkloadPod, string) {
	sel, _, err := k8sWorkloadSelector(ns, name)
	if err != nil {
		return nil, fmt.Sprintf("no Service %q in %s", name, ns)
	}
	if len(sel) == 0 {
		return nil, fmt.Sprintf("Service %q selects no pod", name)
	}
	pods, _, err := k8sPodsSelected(ns, sel)
	if err != nil {
		return nil, fmt.Sprintf("cannot list the pods behind %q", name)
	}
	if len(pods) == 0 {
		return nil, fmt.Sprintf("no pod behind %q", name)
	}
	return pods, ""
}

// k8sWorkloadClaim resolves <volume> against the pods behind <name>: the
// claim to mount, the pod that mounts it (its node is where the helper goes)
// and the container of that pod the volume is mounted in.
func k8sWorkloadClaim(ns, name, volume string) (claim string, pod *k8sWorkloadPod, container int, why string) {
	pods, why := k8sWorkloadPods(ns, name)
	if why != "" {
		return "", nil, 0, why
	}
	for i := range pods {
		p := &pods[i]
		var mounts []k8sMount
		for _, c := range p.Spec.Containers {
			mounts = append(mounts, c.VolumeMounts...)
		}
		c, w := pickClaim(volume, p.Spec.Volumes, mounts)
		if c == "" {
			why = fmt.Sprintf("%q has no volume %q — %s", name, volume, w)
			continue
		}
		for ci, ct := range p.Spec.Containers {
			if got, _ := pickClaim(c, p.Spec.Volumes, ct.VolumeMounts); got == c {
				return c, p, ci, ""
			}
		}
		return c, p, 0, ""
	}
	return "", nil, 0, why
}

// k8sClaimModes reads a claim's access modes: ReadWriteOncePod is the one that
// cannot be shared with the workload at all, and the one to say so about.
func k8sClaimModes(ns, claim string) []string {
	var pvc struct {
		Spec struct {
			AccessModes []string `json:"accessModes"`
		} `json:"spec"`
	}
	if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/persistentvolumeclaims/"+claim, nil, &pvc); err != nil || code != 200 {
		return nil
	}
	return pvc.Spec.AccessModes
}

// k8sMountPod is the helper pod. Labels carry what a label value may (the
// flag, the workload's name, a folded volume); the session owner is host:port,
// which a label value cannot hold, so it rides an annotation - as the parking
// receipt's owner does. allow is who may reach the helper: this agent's pod
// addresses (mountAllow), what the Service in front of the pod hands the server as
// source, kube-proxy preserving the pod's address on ClusterIP traffic.
//
// The helper is the workload's CLONE (workloadSpec.applyTo): its image, run on
// the agent binary an init container brings, its env and API-backed volumes,
// so that it is also the plug pod a workload without `cat` is read through,
// and its identity: the spec's runAsUser, runAsGroup, runAsNonRoot, fsGroup
// and supplementalGroups, and where the spec names no user, the image's own
// USER, exactly as for the workload. Nobody has to guess who the workload
// runs as: what the developer writes is the workload's by construction.
//
// The pod is one every admission lets in that lets the workload in, the
// `restricted` ones included (OpenShift's SCC, Pod Security): the workload's
// user, no escalation, every capability dropped and the runtime's seccomp
// profile; the server listens above 1024. The one exception is a clone that
// may be root: a workload whose spec neither names a non-root uid nor
// promises runAsNonRoot, so the image's user stands, and it may be root (an
// image whose entrypoint script would drop to its user, which the clone does
// not run). It keeps SETUID and SETGID: a root mount-serve becomes the
// volume's owner before it serves (mountserve.go), which takes both. Such a
// workload is not in a namespace that enforces `restricted` anyway.
func k8sMountPod(ns, helper, name, volume, claim, agentImage, owner, pass string, allow []string, w workloadSpec) map[string]any {
	return k8sHelperPod(ns, helper, name, volume, agentImage, owner, pass, allow, w, nil,
		[]any{map[string]any{"name": "vol", "persistentVolumeClaim": map[string]any{"claimName": claim}}},
		[]any{map[string]any{"name": "vol", "mountPath": mountVolumePath}})
}

// k8sHelperPod is the shape every Kubernetes mount helper has, whatever it
// serves: the workload's clone running mount-serve, with the volumes and the
// mounts the caller gives it besides the clone's own, and env added to the
// server's. volume is what the helper is labelled as serving.
func k8sHelperPod(ns, helper, name, volume, agentImage, owner, pass string, allow []string, w workloadSpec, extraEnv []string, volumes, mounts []any) map[string]any {
	env := []map[string]string{}
	for _, kv := range append(mountEnv(mountUser(pass), pass, "", allow, ""), extraEnv...) {
		k, v, _ := strings.Cut(kv, "=")
		env = append(env, map[string]string{"name": k, "value": v})
	}
	// The workload's image may have no /tmp to note a refusal in.
	env = append(env, map[string]string{"name": smbRefusedEnv, "value": plugBinDir + "/mount-refused"})
	var add []string
	if w.mayBeRoot() {
		add = []string{"SETUID", "SETGID"}
	}
	container := map[string]any{
		"name":            "mount",
		"command":         []string{helperBinary, "mount-serve"},
		"env":             env,
		"ports":           []map[string]any{{"containerPort": smbListenPort}},
		"volumeMounts":    mounts,
		"securityContext": hardened(add...),
	}
	spec := map[string]any{
		"restartPolicy":      "Always",
		"enableServiceLinks": false,
		"volumes":            volumes,
		"containers":         []map[string]any{container},
	}
	pod := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      helper,
			"namespace": ns,
			"labels": map[string]string{
				"app":            "plug-mount",
				mountLabel:       "1",
				mountOfLabel:     name,
				mountVolumeLabel: labelSafe(volume),
				mountHelperLabel: helper,
			},
			"annotations": map[string]string{
				sessionOwnerLabel: owner,
				mountVolumeLabel:  volume,
			},
		},
		"spec": spec,
	}
	// On the workload's node (w.node): a ReadWriteOnce claim is shared there,
	// and nowhere else.
	w.applyTo(pod, agentImage)
	return pod
}

// mountHelperLabel is the pod label the helper's Service selects on: the
// helper's own name, one pod behind one name.
const mountHelperLabel = "plug.mount.helper"

// k8sMountService is the Service that gives the helper pod a NAME the cluster
// resolves: plug's own (k8sManaged, so the Service sweep reaps it with a dead
// session's names) and a mount's (mountLabel), selecting the one pod. Port
// 445, the one the client is told, to the port the server listens on.
func k8sMountService(ns, helper, owner string) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name":        helper,
			"namespace":   ns,
			"labels":      map[string]string{k8sManaged: "plug", mountLabel: "1"},
			"annotations": map[string]string{sessionOwnerLabel: owner},
		},
		"spec": map[string]any{
			"selector": map[string]string{mountHelperLabel: helper},
			"ports":    []map[string]any{{"name": "smb", "port": 445, "targetPort": smbListenPort}},
		},
	}
}

// labelSafe folds a value into what a label value accepts: a path is not one,
// and the share's token (mountWorkloadVolume) starts with what a label may not.
func labelSafe(v string) string {
	if v == mountWorkloadVolume {
		return "workload"
	}
	if strings.HasPrefix(v, "/") {
		sum := sha256.Sum256([]byte(v))
		return "path-" + hex.EncodeToString(sum[:])[:12]
	}
	return v
}

func k8sMountVolume(ns, name, volume, agentPort, pass string) {
	claim, wpod, wc, why := k8sWorkloadClaim(ns, name, volume)
	if claim == "" {
		answer("error: %s", why)
	}
	node := wpod.Spec.NodeName
	for _, m := range k8sClaimModes(ns, claim) {
		if m == "ReadWriteOncePod" {
			answer("error: claim %q is ReadWriteOncePod — one pod at a time, so no helper can mount it beside %q", claim, name)
		}
	}
	image, err := k8sHelperImage()
	if err != nil {
		answer("error: cannot tell the image that brings the mount helper plug's binary: %v", err)
	}
	raw, err := k8sRawPod(ns, wpod.Metadata.Name)
	if err != nil {
		answer("error: reading pod %s: %v", wpod.Metadata.Name, err)
	}
	w := workloadSpecOf(raw, wpod.Spec.Containers[wc].Name)
	if w.image == "" {
		answer("error: pod %s names no image for its container %s", wpod.Metadata.Name, wpod.Spec.Containers[wc].Name)
	}
	helper := mountHelperName(name, volume, agentPort)
	owner := sessionOwner(k8sSelfIP(), []portPair{{agent: agentPort}})
	body := k8sMountPod(ns, helper, name, volume, claim, image, owner, pass, mountAllow(k8sSelfIP()), w)
	if why := k8sStartHelper(ns, helper, owner, body); why != "" {
		answer("error: %s", why)
	}
	if !k8sAwaitHelper(ns, helper) {
		answer("error: the mount helper pod got no address in 30s: is the claim %q bindable on node %q?", claim, node)
	}
	answer("%s", mountReply(helper, pass))
}

// k8sStartHelper creates the helper pod and the Service in front of it, and
// says why it could not, "" once both are there. A leftover pod or Service of
// this name is this session's earlier try (the name carries the port), and
// is replaced.
func k8sStartHelper(ns, helper, owner string, body map[string]any) string {
	if code, _ := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/"+helper, nil, nil); code == 200 {
		if err := k8sDeletePodAndWait(ns, helper, 30*time.Second); err != nil {
			return fmt.Sprintf("replacing the previous mount helper: %v", err)
		}
	}
	code, err := k8sAPI("POST", "/api/v1/namespaces/"+ns+"/pods", body, nil)
	if code == 403 {
		return "this agent's RBAC cannot create pods, which a mount helper is: re-apply deploy/plug-k8s.yaml (pods: create, delete)"
	}
	if err != nil {
		return fmt.Sprintf("creating the mount helper pod: %v", err)
	}
	_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/services/"+helper, nil, nil)
	if _, err := k8sAPI("POST", "/api/v1/namespaces/"+ns+"/services", k8sMountService(ns, helper, owner), nil); err != nil {
		_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+helper, nil, nil)
		return fmt.Sprintf("creating the mount helper's Service: %v", err)
	}
	return ""
}

// k8sAwaitHelper waits for the helper's address, and the server started, for
// as long as the address took before: on the workload's node, its image is
// pulled, and the start is seconds. A pod the kubelet will never start (an
// image it cannot pull, an init container that could not bring the binary, a
// Secret the spec names that is not there) is said at once, in its own words,
// and removed. One that is only slow is answered with its address, and the
// client keeps probing the port. false when no address came; the pod and its
// Service are removed then too.
func k8sAwaitHelper(ns, helper string) bool {
	drop := func() {
		_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+helper, nil, nil)
		_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/services/"+helper, nil, nil)
	}
	ip := ""
	for i := 0; i < 60; i++ {
		var pod k8sPodState
		if c, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/"+helper, nil, &pod); err == nil && c == 200 {
			ip = pod.Status.PodIP
			if why := pod.startFailure(); why != "" {
				drop()
				answer("error: the mount helper %s cannot start: %s", helper, why)
			}
			if ip != "" && (pod.Status.Phase == "Running" || pod.Status.Phase == "Failed") {
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	if ip == "" {
		drop()
		return false
	}
	return true
}

func k8sUnmountVolume(ns, helper string) error {
	if code, err := k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/services/"+helper, nil, nil); err != nil && code != 404 {
		return fmt.Errorf("removing the mount helper's Service %s: %v", helper, err)
	}
	code, err := k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+helper, nil, nil)
	if err != nil && code != 404 {
		return fmt.Errorf("removing the mount helper pod %s: %v", helper, err)
	}
	return nil
}

// k8sDeletePodAndWait deletes and waits for the name to be free, which a
// re-create needs: a pod being terminated still holds its name.
func k8sDeletePodAndWait(ns, pod string, d time.Duration) error {
	if code, err := k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+pod, nil, nil); err != nil && code != 404 {
		return err
	}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if code, _ := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/"+pod, nil, nil); code == 404 {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("pod %s is still terminating after %s", pod, d)
}

// ── Reaping ──────────────────────────────────────────────────────────────────

// sweepMountHelpers is the live-mount half of every sweep (boot and periodic):
// a helper whose session no longer answers is a crashed or killed session's
// leftover, and it goes. Nothing to restore - a mount parks nothing - so this
// is simpler than the signpost's sweep; the ownership rule is the same.
func sweepMountHelpers() {
	switch {
	case k8sAvailable():
		k8sSweepMountHelpers(k8sNamespace())
	case dockerAvailable():
		dockerSweepMountHelpers()
	}
}

// dockerSweepMountHelpers reaps the helpers of dead sessions: the containers
// (Compose, plain), and on a manager the services and the secrets that carry
// their passwords. A helper parks nothing, so each is only live or gone.
//
// A helper another LIVE agent made is that agent's to judge, as a signpost is
// (the sweep's rule 3): every agent on one engine sees every helper, and one
// dial that failed from a neighbour (a slow lookup on a loaded overlay) took a
// live session's mount away seconds after it was made. Each removal is said,
// with the session that did not answer: a silent one could only be guessed at.
func dockerSweepMountHelpers() {
	mine := ""
	if self, err := dockerSelf(); err == nil {
		mine = self.owner()
	}
	swarm := swarmManager()
	sweep(func() []sweepItem {
		list, err := dockerContainersLabelled(mountLabel)
		if err != nil {
			return nil
		}
		items := make([]sweepItem, 0, len(list))
		for _, c := range list {
			id, owner, session := c.Id, c.Labels[mountOwnerLabel], c.Labels[sessionOwnerLabel]
			name := id[:min(12, len(id))]
			if len(c.Names) > 0 {
				name = strings.TrimPrefix(c.Names[0], "/")
			}
			items = append(items, sweepItem{
				live: func() bool { return sessionLive(session) },
				held: func() bool { return owner != mine && ownerAlive(owner, swarm) },
				drop: func() {
					gcNote("removed the mount helper %s: its session (%s) did not answer", name, session)
					_, _ = dockerAPI("DELETE", "/containers/"+id+"?force=1", nil, nil)
				},
			})
		}
		return items
	})
	if !swarm {
		return
	}
	// The helpers' secrets, by the same filter: one whose service is gone (the
	// pass above, an unmount, a create that failed after the secret was made)
	// has nobody left to read it. One still in use refuses to go, and comes
	// back next pass.
	for _, kind := range []string{"services", "secrets"} {
		sweep(swarmMountObjects(kind, mine))
	}
	// The reader services too (swarmreader.go): one a dead verb left holds a
	// copy of a workload's secrets, and goes once it has expired.
	sweep(swarmReaderServices(time.Now()))
}

// swarmMountObjects is the mount helpers' services, or their secrets, as the
// sweep sees them.
func swarmMountObjects(kind, mine string) sweepTarget {
	return func() []sweepItem {
		list, err := swarmObjectsLabelled(kind, mountLabel)
		if err != nil {
			return nil
		}
		items := make([]sweepItem, 0, len(list))
		for _, s := range list {
			id, name := s.ID, s.Spec.Name
			owner, session := s.Spec.Labels[mountOwnerLabel], s.Spec.Labels[sessionOwnerLabel]
			items = append(items, sweepItem{
				live: func() bool { return sessionLive(session) },
				held: func() bool { return owner != mine && ownerAlive(owner, true) },
				drop: func() {
					if kind == "services" {
						gcNote("removed the mount helper %s: its session (%s) did not answer", name, session)
					}
					_, _ = dockerAPI("DELETE", "/"+kind+"/"+id, nil, nil)
				},
			})
		}
		return items
	}
}

func k8sSweepMountHelpers(ns string) {
	// The reader pods too: a plug pod started to read a distroless workload
	// holds a copy of its Secrets, and goes once it has expired.
	k8sSweepReaderPods(ns, time.Now())
	sweep(func() []sweepItem {
		var list struct {
			Items []struct {
				Metadata struct {
					Name        string            `json:"name"`
					Annotations map[string]string `json:"annotations"`
				} `json:"metadata"`
			} `json:"items"`
		}
		if _, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods?labelSelector="+url.QueryEscape(mountLabel+"=1"), nil, &list); err != nil {
			return nil
		}
		items := make([]sweepItem, 0, len(list.Items))
		for _, p := range list.Items {
			name, session := p.Metadata.Name, p.Metadata.Annotations[sessionOwnerLabel]
			items = append(items, sweepItem{
				live: func() bool { return sessionLive(session) },
				drop: func() {
					_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/services/"+name, nil, nil)
					_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+name, nil, nil)
				},
			})
		}
		return items
	})
}
