package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Putting a stand-in (standin.go) in place on Kubernetes, and taking it away.
//
//	stand-in <name> <cluster-port>:<agent-port>[,...] <session> <token> [<path>,...]
//	    take the place of the workload behind the Service <name>. <session> and
//	    <token> are the client's, minted once per run: asked again by the same
//	    session (a reconnection), nothing restarts and the answer is where its
//	    stand-in is now. The paths are those --no-mount leaves out. Answers "# "
//	    notes, then one line of key=value fields (standinReply). "error:
//	    unsupported: ..." when what is behind the name cannot be replaced: the
//	    client then has the Service repointed (serve-name). "error: none: ..."
//	    when nothing deployed is behind the name.
//	stand-in <name> - <session> <token> [<path>,...]
//	    the same answer without its relays, for a second process of the session
//	    that holds the name (--dockerrun, whose network is a container's): it
//	    changes nothing.

// standinKinds are the objects whose pods can be given a stand-in, as the
// owner reference of a pod names them.
var standinKinds = []string{"deployments", "statefulsets"}

const (
	// standinSilentAnn stamps when a stand-in's session was first found not to
	// answer. The commonest reason is an agent that restarted, whose sessions
	// are seconds from reconnecting; restoring at once would restart the
	// workload twice for each of them.
	standinSilentAnn   = "plug.standin.silent"
	standinSilentGrace = 30 * time.Second
	standinStartWait   = 3 * time.Minute
	standinEditTries   = 5
)

// errStandinTakenBack: something else that owns the object, a GitOps controller,
// put the workload's command back. The session is told, and plug does not edit
// it again: two controllers undoing each other restart the pod for ever.
var errStandinTakenBack = errors.New("the workload's own command was put back by what manages it (Argo CD, Flux...): " +
	"tell it to leave what the field manager \"plug\" writes, " + docURL("continuous-deployment"))

type workloadRef struct{ res, name string }

func (w workloadRef) path(ns string) string {
	return "/apis/apps/v1/namespaces/" + ns + "/" + w.res + "/" + w.name
}

// object is the workload as the verb's answer names it.
func (w workloadRef) object() string { return strings.TrimSuffix(w.res, "s") + "/" + w.name }

func (w workloadRef) String() string { return strings.TrimSuffix(w.res, "s") + " " + w.name }

// workloadOf is the object that owns a pod. A ReplicaSet's own name is its
// Deployment's and the pod-template-hash, which spares a right to read it.
func workloadOf(pod map[string]any) (workloadRef, bool) {
	meta := asMap(pod["metadata"])
	for _, o := range asSlice(meta["ownerReferences"]) {
		m := asMap(o)
		if ctl, _ := m["controller"].(bool); !ctl {
			continue
		}
		name := asString(m["name"])
		switch asString(m["kind"]) {
		case "StatefulSet":
			return workloadRef{"statefulsets", name}, true
		case "ReplicaSet":
			hash := asString(asMap(meta["labels"])["pod-template-hash"])
			if d, ok := strings.CutSuffix(name, "-"+hash); ok && hash != "" {
				return workloadRef{"deployments", d}, true
			}
		}
	}
	return workloadRef{}, false
}

// What a session writes in a workload is the API server's to tell apart: it
// records it under this field manager, and a GitOps controller told to leave
// what plug manages alone does so for the length of the session. Put back
// under another name, nothing is plug's any more, and the controller deploys
// the next change of any of it as it would have.
const (
	fieldsOfSession = "plug"
	fieldsGivenBack = "plug-restore"
)

// editWorkload reads the object, applies f, and patches what f changed, again
// when somebody else changed the object in between. f returning nil means
// there is nothing to do.
func editWorkload(ns string, w workloadRef, f func(map[string]any) (map[string]any, error)) (int, error) {
	for i := 0; ; i++ {
		var obj map[string]any
		if code, err := k8sAPI("GET", w.path(ns), nil, &obj); err != nil {
			return code, err
		}
		after, err := f(obj)
		if err != nil || after == nil {
			return 0, err
		}
		manager := fieldsOfSession
		if _, held, _ := standinReceiptOf(after); !held {
			manager = fieldsGivenBack
		}
		code, err := k8sMergePatch(w.path(ns)+"?fieldManager="+manager, standinPatch(obj, after))
		if code != 409 || i == standinEditTries {
			return code, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// containerPortOf resolves a Service port to the number the container listens
// on; false when the Service has no such port.
func containerPortOf(svcPorts []any, spec map[string]any, cluster string) (string, bool) {
	for _, p := range svcPorts {
		m := asMap(p)
		if n, ok := asInt64(m["port"]); !ok || strconv.FormatInt(n, 10) != cluster {
			continue
		}
		if m["targetPort"] == nil {
			return cluster, true
		}
		return portNumber(m["targetPort"], asSlice(spec["containers"]))
	}
	return "", false
}

// portNumber is a port given as a number, or as the name one of the containers
// declares.
func portNumber(v any, containers []any) (string, bool) {
	if n, ok := asInt64(v); ok {
		return strconv.FormatInt(n, 10), true
	}
	name := asString(v)
	if _, err := strconv.Atoi(name); err == nil {
		return name, true
	}
	for _, c := range containers {
		for _, p := range asSlice(asMap(c)["ports"]) {
			if n, ok := asInt64(asMap(p)["containerPort"]); ok && name != "" && asString(asMap(p)["name"]) == name {
				return strconv.FormatInt(n, 10), true
			}
		}
	}
	return "", false
}

// containerListening is the container that declares one of the ports, or the
// first: a port need not be declared to be listened on.
func containerListening(spec map[string]any, ports []string) map[string]any {
	cs := asSlice(spec["containers"])
	for _, c := range cs {
		for _, p := range asSlice(asMap(c)["ports"]) {
			if n, ok := asInt64(asMap(p)["containerPort"]); ok && slices.Contains(ports, strconv.FormatInt(n, 10)) {
				return asMap(c)
			}
		}
	}
	if len(cs) == 0 {
		return nil
	}
	return asMap(cs[0])
}

// standinShare is what the stand-in mounts a second time, under liveRoot, to
// serve it: the container's files the kubelet fills (read-only) and the data
// volumes of the whole pod. It is the workload's own pod, so a
// ReadWriteOncePod claim is no obstacle.
func standinShare(obj map[string]any, container string, leaveOut map[string]bool) (mounts []any, plan sharePlan) {
	spec := podTemplateSpec(obj)
	files, claims := map[string]bool{}, map[string]bool{}
	for _, v := range asSlice(spec["volumes"]) {
		m := asMap(v)
		files[asString(m["name"])] = copyableVolume(m)
		claims[asString(m["name"])] = asMap(m["persistentVolumeClaim"]) != nil
	}
	for _, t := range asSlice(asMap(obj["spec"])["volumeClaimTemplates"]) {
		claims[asString(asMap(asMap(t)["metadata"])["name"])] = true
	}
	seen := map[string]bool{}
	for _, c := range asSlice(spec["containers"]) {
		own := asString(asMap(c)["name"]) == container
		for _, m := range asSlice(asMap(c)["volumeMounts"]) {
			mm := asMap(m)
			vol, p := asString(mm["name"]), path.Clean(asString(mm["mountPath"]))
			file := files[vol] && own && !isServiceAccountMount(p)
			if (!file && !claims[vol]) || seen[p] || leftOut(p, leaveOut) {
				continue
			}
			seen[p] = true
			if !volumeArgOK(p) || p == "/" {
				plan.notes = append(plan.notes, p+": not served live, its path does not fit the reply")
				continue
			}
			cp := deepCopyJSON(mm).(map[string]any)
			cp["mountPath"] = liveRoot + p
			if file {
				cp["readOnly"] = true
				plan.files = append(plan.files, p)
			} else {
				plan.paths = append(plan.paths, p)
			}
			mounts = append(mounts, cp)
		}
	}
	return mounts, plan
}

// probePorts are the ports the container's probes reach, those asked over
// plain HTTP apart.
func probePorts(c map[string]any) (all, http []string) {
	for _, f := range probeFields {
		probe := asMap(c[f])
		if probe == nil || !standinAnswers(probe) {
			continue
		}
		h := asMap(probe["httpGet"])
		v := asMap(probe["tcpSocket"])["port"]
		if h != nil {
			v = h["port"]
		}
		p, ok := portNumber(v, []any{c})
		if !ok {
			continue
		}
		all = append(all, p)
		if h != nil {
			http = append(http, p)
		}
	}
	return all, http
}

func doStandin(cmd []string) {
	if (len(cmd) != 5 && len(cmd) != 6) || !nameRe.MatchString(cmd[1]) || !passArgOK(cmd[3]) || !passArgOK(cmd[4]) {
		answer("error: usage: stand-in <name> <cluster-port>:<agent-port>[,…] <session> <token> [<path>,…]")
	}
	leaveOut := map[string]bool{}
	if len(cmd) == 6 {
		leaveOut = parseLeaveOut(cmd[5])
	}
	if !k8sAvailable() && !dockerAvailable() {
		answer("error: none: this agent has no orchestrator access")
	}
	if cmd[2] == "-" {
		if !k8sAvailable() {
			dockerStandin(cmd[1], nil, cmd[3], cmd[4], leaveOut)
		}
		k8sStandinWhere(k8sNamespace(), cmd[1], cmd[3], leaveOut)
	}
	pairs := parsePairs(cmd[2])
	if held := leaseHolder(cmd[1]); nameTaken(held, pairs, agentPortLive) {
		answer(nameHeldRefusal, cmd[1], heldBy(cmd[1], held))
	}
	takeNameLease(cmd[1], pairs[0].agent)
	if !k8sAvailable() {
		dockerStandin(cmd[1], pairs, cmd[3], cmd[4], leaveOut)
	}
	k8sStandin(k8sNamespace(), cmd[1], pairs, cmd[3], cmd[4], leaveOut)
}

func standinUnsupported(format string, a ...any) {
	answer("error: unsupported: %s", fmt.Sprintf(format, a...))
}

func k8sStandin(ns, name string, pairs []portPair, session, token string, leaveOut map[string]bool) {
	self := k8sSelfIP()
	if self == "" {
		standinUnsupported("this agent does not know its own address")
	}
	var svc map[string]any
	if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/services/"+name, nil, &svc); err != nil {
		if code == 404 {
			answer("error: none: no Service %q", name)
		}
		standinUnsupported("the Service %q cannot be read (%d)", name, code)
	}
	meta, sspec := asMap(svc["metadata"]), asMap(svc["spec"])
	sel := map[string]string{}
	for k, v := range asMap(sspec["selector"]) {
		sel[k] = asString(v)
	}
	switch {
	case asString(asMap(meta["labels"])[k8sManaged]) == "plug":
		answer("error: none: %q is a name plug created", name)
	case asString(asMap(meta["annotations"])[k8sParkedAnn]) != "":
		standinUnsupported("the Service %q is held by a session of an older plug", name)
	case len(sel) == 0:
		standinUnsupported("the Service %q selects no pod", name)
	case k8sSelectsAgent(sel, k8sAgentPodLabels()):
		standinUnsupported("the Service %q is in front of this agent", name)
	}
	pods, err := k8sRawPods(ns, sel)
	if err != nil {
		standinUnsupported("the pods behind %q cannot be listed (%v)", name, err)
	}
	ref, pod, why := oneWorkload(pods)
	if why != "" {
		standinUnsupported("%s behind %q", why, name)
	}
	if hn, _ := asMap(pod["spec"])["hostNetwork"].(bool); hn {
		standinUnsupported("the %s is on its node's network", ref)
	}
	ports := make([]string, len(pairs))
	for i, p := range pairs {
		cp, ok := containerPortOf(asSlice(sspec["ports"]), asMap(pod["spec"]), p.cluster)
		if !ok {
			standinUnsupported("the Service %q has no port %s", name, p.cluster)
		}
		ports[i] = cp
	}
	image, err := k8sHelperImage()
	if err != nil {
		answer("error: cannot tell the image that brings plug's binary into %s: %v", ref, err)
	}
	owner := sessionOwner(self, pairs)
	var plan sharePlan
	var refused error
	code, err := editWorkload(ns, ref, func(obj map[string]any) (map[string]any, error) {
		r, held, rerr := standinReceiptOf(obj)
		if rerr != nil {
			refused = fmt.Errorf("%s: %v (annotation %s)", ref, rerr, standinAnn)
			return nil, nil
		}
		base := obj
		if held {
			if r.Session != session && sessionLive(r.Owner) {
				refused = fmt.Errorf(nameHeldRefusal, name, heldBy(name, ownerPort(r.Owner)))
				return nil, nil
			}
			back, err := withoutStandin(obj)
			if err != nil {
				return nil, err
			}
			base = back
			if r.Session == session && !isStandinCommand(asSlice(asMap(containerNamed(podTemplateSpec(obj), r.Container))["command"])) {
				refused = errStandinTakenBack
				return nil, nil
			}
		}
		c := containerListening(podTemplateSpec(base), ports)
		if held && r.Session == session {
			c = containerNamed(podTemplateSpec(base), r.Container)
		}
		if c == nil {
			return nil, errors.New("it has no container")
		}
		container := asString(c["name"])
		var mounts []any
		mounts, plan = standinShare(base, container, leaveOut)
		if held && r.Session == session {
			// This session's own, still there: only who answers for it changes.
			out := deepCopyJSON(obj).(map[string]any)
			r.Owner = owner
			if !slices.Contains(r.Names, name) {
				r.Names = append(r.Names, name)
			}
			dropAnnotation(asMap(out["metadata"]), standinSilentAnn)
			return out, setStandinReceipt(out, r)
		}
		listen, http := probePorts(c)
		listen = append(listen, ports...)
		for _, p := range asSlice(sspec["ports"]) {
			// Every port of the Service, so another -s of this session on the
			// same workload finds its port open without a second restart.
			if n, ok := asInt64(asMap(p)["port"]); ok {
				if cp, ok := containerPortOf(asSlice(sspec["ports"]), podTemplateSpec(base), strconv.FormatInt(n, 10)); ok {
					listen = append(listen, cp)
				}
			}
		}
		for _, p := range asSlice(c["ports"]) {
			if n, ok := asInt64(asMap(p)["containerPort"]); ok && asString(asMap(p)["protocol"]) != "UDP" {
				listen = append(listen, strconv.FormatInt(n, 10))
			}
		}
		slices.Sort(listen)
		env := []string{standinPortsEnv + "=" + strings.Join(slices.Compact(listen), " "), standinHTTPEnv + "=" + strings.Join(http, " ")}
		if len(mounts) > 0 {
			env = append(env, standinShareEnv+"=1")
			if len(plan.paths) > 0 {
				env = append(env, standinOwnerEnv+"="+liveRoot+plan.paths[0])
			}
		}
		return withStandin(base, standinPlan{owner: owner, session: session, name: name, container: container, token: token,
			init: workloadSpecOf(pod, container).initContainer(image), mounts: mounts, env: env})
	})
	switch {
	case errors.Is(refused, errStandinTakenBack):
		// What the controller left of the stand-in (it only owns the command)
		// goes too, and the session is served the other way.
		if _, rerr := k8sRestoreStandin(ns, ref); rerr != nil {
			answer("error: %v, and clearing what is left of the stand-in failed: %v", refused, rerr)
		}
		standinUnsupported("%v", refused)
	case refused != nil:
		answer("%s", withErrorPrefix(refused.Error()))
	case code == 403:
		standinUnsupported("this agent may not edit the %s: re-apply deploy/plug-k8s.yaml", ref)
	case err != nil:
		answer("error: taking the place of the %s: %v", ref, err)
	}
	ips, note, err := awaitStandin(ns, ref, sel, session, standinStartWait)
	if err == nil && len(plan.files)+len(plan.paths) > 0 {
		err = k8sStandinShareService(ns, name, session, owner, sel)
	}
	if errors.Is(err, errStandinTakenBack) {
		_, _ = k8sRestoreStandin(ns, ref)
		standinUnsupported("%v", err)
	}
	if err != nil {
		if _, rerr := k8sRestoreStandin(ns, ref); rerr != nil {
			answer("error: the stand-in for the %s did not start (%v), and putting the workload back failed: %v - the sweep retries every minute", ref, err, rerr)
		}
		answer("error: the stand-in for the %s did not start, and the workload is being put back: %v", ref, err)
	}
	if note != "" {
		plan.notes = append(plan.notes, note)
	}
	answer("%s", standinReply(ref.object(), standinShareName(name, session), ips, mountAllow(self), ports, self, pairs, plan))
}

// k8sStandinWhere answers where the stand-in a session holds for name is.
func k8sStandinWhere(ns, name, session string, leaveOut map[string]bool) {
	list, err := k8sStandins(ns)
	if err != nil {
		answer("error: cannot list the workloads: %v", err)
	}
	for _, h := range list {
		if h.receipt.Session != session || !slices.Contains(h.receipt.Names, name) {
			continue
		}
		var svc, obj map[string]any
		if _, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/services/"+name, nil, &svc); err != nil {
			answer("error: the Service %q cannot be read: %v", name, err)
		}
		if _, err := k8sAPI("GET", h.ref.path(ns), nil, &obj); err != nil {
			answer("error: the %s cannot be read: %v", h.ref, err)
		}
		sel := map[string]string{}
		for k, v := range asMap(asMap(svc["spec"])["selector"]) {
			sel[k] = asString(v)
		}
		base, err := withoutStandin(obj)
		if err != nil {
			answer("error: %s: %v", h.ref, err)
		}
		_, plan := standinShare(base, h.receipt.Container, leaveOut)
		ips, note, err := awaitStandin(ns, h.ref, sel, session, standinStartWait)
		if err != nil {
			answer("error: %s: %v", h.ref, err)
		}
		if note != "" {
			plan.notes = append(plan.notes, note)
		}
		c := containerNamed(podTemplateSpec(obj), h.receipt.Container)
		if slices.ContainsFunc(h.receipt.Changed, func(s standinChange) bool { return !s.holds(c) }) {
			plan.notes = append(plan.notes, "what manages the "+h.ref.String()+" (Argo CD, Flux...) undid some of what plug wrote in it, "+
				"which restarts its pods: tell it to leave what the field manager \""+fieldsOfSession+"\" writes")
		}
		answer("%s", standinReply(h.ref.object(), standinShareName(name, session), ips, mountAllow(k8sSelfIP()), nil, k8sSelfIP(), nil, plan))
	}
	answer("error: none: this session holds no stand-in for %q", name)
}

// standinShareName is the Service in front of the share a stand-in serves. It
// follows the session, not an agent port, so a reconnection leaves the
// developer's mount where it is.
func standinShareName(name, session string) string {
	return mountHelperName(name, mountWorkloadVolume, session)
}

// k8sStandinPodIP is the address of a stand-in behind a share's Service.
func k8sStandinPodIP(ns, service string) string {
	var svc map[string]any
	if _, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/services/"+service, nil, &svc); err != nil {
		return ""
	}
	sel := map[string]string{}
	for k, v := range asMap(asMap(svc["spec"])["selector"]) {
		sel[k] = asString(v)
	}
	if len(sel) == 0 {
		return ""
	}
	pods, err := k8sRawPods(ns, sel)
	if err != nil {
		return ""
	}
	for _, p := range pods {
		if standinRuns(p) && asString(asMap(p["metadata"])["deletionTimestamp"]) == "" {
			if ip := asString(asMap(p["status"])["podIP"]); ip != "" {
				return ip
			}
		}
	}
	return ""
}

// k8sStandinShareService creates that Service, or says it is this owner's now.
// It selects as the workload's own does, and keeps a client on one replica.
func k8sStandinShareService(ns, name, session, owner string, sel map[string]string) error {
	helper := standinShareName(name, session)
	svc := k8sMountService(ns, helper, owner)
	spec := asMap(svc["spec"])
	spec["selector"], spec["sessionAffinity"] = sel, "ClientIP"
	code, err := k8sAPI("POST", "/api/v1/namespaces/"+ns+"/services", svc, nil)
	if code == 409 {
		_, err = k8sMergePatch("/api/v1/namespaces/"+ns+"/services/"+helper, map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{sessionOwnerLabel: owner, lingerLabel: nil}}})
	}
	if err != nil {
		return fmt.Errorf("the Service in front of its files: %v", err)
	}
	return nil
}

func withErrorPrefix(s string) string {
	if strings.HasPrefix(s, "error:") {
		return s
	}
	return "error: " + s
}

// standinReply is the verb's answer.
func standinReply(what, shareHost string, ips, allow, ports []string, self string, pairs []portPair, plan sharePlan) string {
	var b strings.Builder
	for _, n := range plan.notes {
		b.WriteString("# " + n + "\n")
	}
	fmt.Fprintf(&b, "stand-in workload=%s port=%d share=%s share-host=%s share-port=%s allow=%s", what,
		standinCtlPort, smbDefaultShare, shareHost, mountHelperPort, strings.Join(allow, ","))
	for _, ip := range ips {
		b.WriteString(" host=" + ip)
	}
	for i, p := range pairs {
		b.WriteString(" relay=" + ports[i] + "=" + sessionOwner(self, []portPair{p}))
	}
	for _, f := range plan.files {
		b.WriteString(" file=" + f)
	}
	for _, v := range plan.paths {
		b.WriteString(" volume=" + v)
	}
	return b.String()
}

func k8sRawPods(ns string, sel map[string]string) ([]map[string]any, error) {
	var list struct {
		Items []map[string]any `json:"items"`
	}
	_, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods?labelSelector="+url.QueryEscape(labelSelector(sel)), nil, &list)
	return list.Items, err
}

// oneWorkload is the object behind the pods and one of its pods, a running
// one when there is one.
func oneWorkload(pods []map[string]any) (ref workloadRef, pod map[string]any, why string) {
	for _, p := range pods {
		w, ok := workloadOf(p)
		if !ok {
			return ref, nil, "a pod that neither a Deployment nor a StatefulSet owns is"
		}
		if pod != nil && w != ref {
			return ref, nil, "more than one workload is"
		}
		if ref = w; pod == nil || asString(asMap(p["status"])["phase"]) == "Running" {
			pod = p
		}
	}
	if pod == nil {
		return ref, nil, "no pod is"
	}
	return ref, pod, ""
}

// awaitStandin waits until every pod behind sel is this session's stand-in and
// runs, and the workload's own are gone: until then the workload may still
// take work of its own (a message from a queue). One still stopping when a
// stand-in has long been up is said rather than waited for.
func awaitStandin(ns string, ref workloadRef, sel map[string]string, session string, budget time.Duration) (ips []string, note string, err error) {
	deadline := time.Now().Add(budget)
	for {
		pods, lerr := k8sRawPods(ns, sel)
		ips = nil
		starting, stopping := 0, 0
		for _, p := range pods {
			meta, status := asMap(p["metadata"]), asMap(p["status"])
			phase := asString(status["phase"])
			mine := asString(asMap(meta["annotations"])[standinPodAnn]) == session
			switch {
			case phase == "Succeeded" || phase == "Failed" && !mine:
			case !mine || asString(meta["deletionTimestamp"]) != "":
				stopping++
			case phase == "Running" && standinRuns(p) && asString(status["podIP"]) != "":
				ips = append(ips, asString(status["podIP"]))
			default:
				starting++
				var st k8sPodState
				if b, jerr := json.Marshal(p); jerr == nil && json.Unmarshal(b, &st) == nil {
					if why := st.startFailure(); why != "" {
						return nil, "", errors.New(why)
					}
				}
			}
		}
		if lerr == nil && len(ips) > 0 && starting == 0 && stopping == 0 {
			return ips, "", nil
		}
		var obj map[string]any
		if _, gerr := k8sAPI("GET", ref.path(ns), nil, &obj); gerr == nil {
			r, held, _ := standinReceiptOf(obj)
			if !held || !isStandinCommand(asSlice(asMap(containerNamed(podTemplateSpec(obj), r.Container))["command"])) {
				return nil, "", errStandinTakenBack
			}
		}
		if time.Now().After(deadline) {
			if len(ips) > 0 {
				return ips, fmt.Sprintf("%d pod(s) of the workload are still stopping, and may take work until they have", stopping), nil
			}
			if lerr != nil {
				return nil, "", lerr
			}
			return nil, "", fmt.Errorf("no pod of it ran within %s", budget)
		}
		time.Sleep(standinPoll)
	}
}

var standinPoll = 500 * time.Millisecond

// standinRuns: the container that is the stand-in has started.
func standinRuns(pod map[string]any) bool {
	for _, c := range asSlice(asMap(pod["spec"])["containers"]) {
		if !isStandinCommand(asSlice(asMap(c)["command"])) {
			continue
		}
		for _, s := range asSlice(asMap(pod["status"])["containerStatuses"]) {
			if m := asMap(s); asString(m["name"]) == asString(asMap(c)["name"]) {
				return asMap(asMap(m["state"])["running"]) != nil
			}
		}
	}
	return false
}

// k8sRestoreStandin puts the workload back, and removes the Services in front
// of its share. False when there was no stand-in.
func k8sRestoreStandin(ns string, w workloadRef) (bool, error) {
	was := false
	var names []string
	session := ""
	_, err := editWorkload(ns, w, func(obj map[string]any) (map[string]any, error) {
		r, held, err := standinReceiptOf(obj)
		if was = held; !held || err != nil {
			return nil, err
		}
		names, session = r.Names, r.Session
		out, err := withoutStandin(obj)
		if err == nil {
			dropAnnotation(asMap(out["metadata"]), standinSilentAnn)
		}
		return out, err
	})
	for _, n := range names {
		_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/services/"+standinShareName(n, session), nil, nil)
	}
	return was, err
}

type standinHeld struct {
	ref     workloadRef
	receipt standinReceipt
	silent  string
	err     error
}

// k8sStandins lists the workloads of the namespace that carry a receipt.
func k8sStandins(ns string) ([]standinHeld, error) {
	var out []standinHeld
	for _, res := range standinKinds {
		var list struct {
			Items []map[string]any `json:"items"`
		}
		if code, err := k8sAPI("GET", "/apis/apps/v1/namespaces/"+ns+"/"+res, nil, &list); err != nil {
			if code == 403 {
				continue // no right to read them is no right to have edited one
			}
			return out, err
		}
		for _, obj := range list.Items {
			r, held, err := standinReceiptOf(obj)
			if !held {
				continue
			}
			meta := asMap(obj["metadata"])
			out = append(out, standinHeld{workloadRef{res, asString(meta["name"])}, r, asString(asMap(meta["annotations"])[standinSilentAnn]), err})
		}
	}
	return out, nil
}

// k8sUnserveStandin releases a name a stand-in serves; the workload is put
// back with the last one. False when no stand-in serves it.
func k8sUnserveStandin(ns, name string) (bool, error) {
	list, err := k8sStandins(ns)
	if err != nil {
		return false, err
	}
	for _, h := range list {
		if !slices.Contains(h.receipt.Names, name) {
			continue
		}
		if len(h.receipt.Names) == 1 {
			_, err := k8sRestoreStandin(ns, h.ref)
			return true, err
		}
		_, err := editWorkload(ns, h.ref, func(obj map[string]any) (map[string]any, error) {
			r, held, err := standinReceiptOf(obj)
			if !held || err != nil {
				return nil, err
			}
			r.Names = slices.DeleteFunc(r.Names, func(n string) bool { return n == name })
			out := deepCopyJSON(obj).(map[string]any)
			return out, setStandinReceipt(out, r)
		})
		return true, err
	}
	return false, nil
}

// standinLater runs f after d; a var so a test's sweep plans nothing.
//
// The timer runs f on a goroutine of its own, with nothing above it: captureVerb
// takes a verb's ending and lets any other panic go on up, and up from here is
// the end of the process. One workload whose receipt could not be read took the
// agent down, every session with it, at each pass. Said, and the next pass
// looks again.
var standinLater = func(d time.Duration, f func()) {
	time.AfterFunc(d, func() {
		defer func() {
			if r := recover(); r != nil {
				gcNote("the look at the stand-ins did not finish (%v); the next sweep looks again", r)
			}
		}()
		_, _ = captureVerb(f)
	})
}

// standinSweepItem is one workload a stand-in replaced, as the sweep sees it:
// put back once its session has been silent for the length of the grace.
// stamp records since when ("" forgets it), again looks at them all once more.
func standinSweepItem(what, owner, silent string, unreadable error, now time.Time, stamp func(string), putBack func() error, again func(), byHand string) sweepItem {
	return sweepItem{
		key:  "standin:" + what,
		live: func() bool { return unreadable == nil && sessionLive(owner) },
		serving: func() {
			if silent != "" {
				stamp("")
			}
		},
		restore: func() (string, error) {
			if unreadable == nil {
				since, err := strconv.ParseInt(silent, 10, 64)
				if err != nil {
					stamp(strconv.FormatInt(now.Unix(), 10))
					// Looked at again as soon as the grace is over, not at the
					// next round of the sweep.
					standinLater(standinSilentGrace+time.Second, again)
					return "", nil
				}
				if now.Sub(time.Unix(since, 0)) < standinSilentGrace {
					return "", nil
				}
			}
			if err := putBack(); err != nil {
				return "", fmt.Errorf("the %s stays replaced by the stand-in of a session that no longer answers: %v "+
					"- the sweep retries every minute; %s", what, err, byHand)
			}
			gcNote("put the %s back: its session (%s) is gone", what, owner)
			return "", nil
		},
	}
}

// k8sSweepStandins puts back the workloads whose session is gone for good.
func k8sSweepStandins(ns string, now time.Time) {
	sweep(func() []sweepItem {
		list, err := k8sStandins(ns)
		if err != nil {
			gcNote("cannot list the workloads of %s (%v): those a dead session replaced were NOT put back", ns, err)
		}
		items := make([]sweepItem, 0, len(list))
		for _, h := range list {
			items = append(items, standinSweepItem(h.ref.String()+" in "+ns, h.receipt.Owner, h.silent, h.err, now,
				func(v string) {
					var ann any
					if v != "" {
						ann = v
					}
					_, _ = k8sMergePatch(h.ref.path(ns)+"?fieldManager="+fieldsOfSession, map[string]any{"metadata": map[string]any{"annotations": map[string]any{standinSilentAnn: ann}}})
				},
				func() error { _, err := k8sRestoreStandin(ns, h.ref); return err },
				func() { k8sSweepStandins(ns, time.Now()) },
				"its receipt is the "+standinAnn+" annotation, and `kubectl rollout undo` puts it back by hand"))
		}
		return items
	})
}
