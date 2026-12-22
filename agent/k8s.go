package agent

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Everything the agent does through the Kubernetes API.
//
// Moved out of main.go, which held all three orchestrators at three thousand
// lines: twenty-six functions for this one, twelve for Docker and five for
// Swarm, interleaved. Nothing here changed, and nothing could: moving a function
// between files of the same package is invisible to the compiler and to the
// linker. What it buys is that reading how a Service is repointed no longer
// means scrolling through how a container is parked.

// k8sAgentDeployment finds the agent's own Deployment (label app=plug, this
// namespace) and the container running the plug image — a pod may carry
// sidecars, and patching the wrong one would be silent.
func k8sAgentDeployment() (depName, container, img string, code int, err error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name  string `json:"name"`
							Image string `json:"image"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	code, err = k8sAPI("GET", "/apis/apps/v1/namespaces/"+k8sNamespace()+"/deployments?labelSelector=app%3Dplug", nil, &list)
	if err != nil || len(list.Items) == 0 {
		return "", "", "", code, err
	}
	dep := list.Items[0]
	for _, c := range dep.Spec.Template.Spec.Containers {
		if strings.Contains(c.Image, "plug") {
			return dep.Metadata.Name, c.Name, c.Image, code, nil
		}
	}
	if len(dep.Spec.Template.Spec.Containers) == 1 {
		c := dep.Spec.Template.Spec.Containers[0]
		return dep.Metadata.Name, c.Name, c.Image, code, nil
	}
	return dep.Metadata.Name, "", "", code, nil
}

// k8sAgentPodLabels is what the agent's own pods are labelled with: the
// template labels of the Deployment carrying app=plug, which is what a Service
// in front of the agent selects on. The manifest's own label is the fallback
// when the Deployment cannot be read (an older RBAC, an embedder's manifest):
// the agent's Service selects at least that, by the same manifest.
func k8sAgentPodLabels() map[string]string {
	var list struct {
		Items []struct {
			Spec struct {
				Template struct {
					Metadata struct {
						Labels map[string]string `json:"labels"`
					} `json:"metadata"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	if _, err := k8sAPI("GET", "/apis/apps/v1/namespaces/"+k8sNamespace()+"/deployments?labelSelector=app%3Dplug", nil, &list); err == nil &&
		len(list.Items) > 0 && len(list.Items[0].Spec.Template.Metadata.Labels) > 0 {
		return list.Items[0].Spec.Template.Metadata.Labels
	}
	return map[string]string{"app": "plug"}
}

// k8sSelectsAgent reports whether a Service's selector matches the agent's own
// pods: every pair of it is among the agent's pod labels, which is how a
// Service selects. That Service is the one in front of the agent (the
// manifest's `plug`), and a takeover must never repoint it: the name the
// developer reaches the agent by would then point at one session's forward,
// and the parked "workload" would be the agent itself. A Service whose
// selector carries keys the agent's pods do not have is a real workload's,
// even when it also carries this agent's own mark (k8sSelectorFallback adds
// `app: plug` to a selector it takes over, and leaves the other keys). Pure,
// so the rule is testable without a cluster.
func k8sSelectsAgent(selector, agentLabels map[string]string) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if agentLabels[k] != v {
			return false
		}
	}
	return true
}

// k8sSelfUpdate updates the agent's own Deployment. A pinned RELEASE tag is
// rewritten to the newest release — a rolling restart alone would re-pull the
// same pin forever. A moving tag keeps the restart-only path (the annotation
// patch `kubectl rollout restart` uses), which makes the node re-pull it per
// its imagePullPolicy — Always in the official manifest.
func k8sSelfUpdate(decide func(string) (string, string, string)) {
	ns := k8sNamespace()
	name, container, img, code, err := k8sAgentDeployment()
	if err != nil {
		if code == 403 {
			answer("error: the deployed RBAC predates self-update — re-apply deploy/plug-k8s.yaml (it adds the deployments grant), or run: kubectl -n %s rollout restart deployment plug", ns)
		}
		answer("error: finding the agent deployment: %v", err)
	}
	if name == "" {
		answer("error: no deployment labeled app=plug in namespace %s — restart the agent's workload by hand", ns)
	}

	target, plan, note := decide(img)
	if plan == planCurrent {
		answer("current %s", note)
	}
	// The restart annotation goes on either way: with a new image it makes the
	// rollout unambiguous, with a moving tag it IS the update.
	template := map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{"plug.softwarity.io/restartedAt": time.Now().UTC().Format(time.RFC3339)},
	}}
	if plan == planRetarget && container != "" {
		template["spec"] = map[string]any{"containers": []map[string]any{
			{"name": container, "image": target},
		}}
	}
	patch := map[string]any{"spec": map[string]any{"template": template}}
	if code, err := k8sMergePatch("/apis/apps/v1/namespaces/"+ns+"/deployments/"+name, patch); err != nil {
		if code == 403 {
			answer("error: the deployed RBAC predates self-update — re-apply deploy/plug-k8s.yaml (it adds the deployments grant), or run: kubectl -n %s rollout restart deployment %s", ns, name)
		}
		answer("error: updating deployment %s: %v", name, err)
	}
	answer("updating deployment %s (namespace %s) — %s", name, ns, note)
}

// ownsAgentPort reports whether port is one of the agent-side ports the caller
// is asking to serve, which makes a probe of it a probe of the caller.
func ownsAgentPort(pairs []portPair, port string) bool {
	for _, p := range pairs {
		if p.agent == port {
			return true
		}
	}
	return false
}

// k8sServiceSessionLive decides whether the session behind a plug Service is
// still there: the one question the serve path and the sweep both ask, with the
// same two sources. owner is the Service's sessionOwnerLabel annotation and
// live dials it; targetPort is the first port's targetPort (the session's agent
// port) and portLive probes it on THIS pod.
//
// An owner that is named is the whole answer, alive or dead: it is an address
// any replica can dial, and the port says nothing a dead owner's silence does
// not. An owner that is NOT named is the case the fallback exists for. The
// annotation is empty when k8sSelfIP found no address (a manifest without the
// downward API, k8sNoteEndpointsGrant), and sessionLive("") reads as dead; the
// sweep then set a live session's Service to linger, cutting its endpoints,
// within the minute. The serve path had always asked the port instead in that
// case, which the single replica such a deployment runs can see; the sweep now
// asks the same. No port at all is a Service nothing could answer for: gone.
// Pure, so the rule is testable without a cluster.
func k8sServiceSessionLive(owner, targetPort string, live func(string) bool, portLive func(string) bool) bool {
	if owner != "" {
		return live(owner)
	}
	return targetPort != "" && portLive(targetPort)
}

// k8sTargetPort reads the targetPort out of a plug Service's ports.
func k8sTargetPort(raw json.RawMessage) string {
	var ports []struct {
		TargetPort any `json:"targetPort"`
	}
	if json.Unmarshal(raw, &ports) != nil || len(ports) == 0 {
		return ""
	}
	switch v := ports[0].TargetPort.(type) {
	case float64:
		return strconv.Itoa(int(v))
	case string:
		return v
	}
	return ""
}

func k8sAvailable() bool {
	_, err := os.Stat(k8sSA + "/token")
	return err == nil
}

func k8sAPI(method, path string, body any, out any) (int, error) {
	return k8sDo(method, path, "application/json", body, out)
}

// k8sMergePatch applies an RFC 7386 JSON merge patch — how the takeover
// repoints a real Service's selector (and how the restore puts it back): object
// keys merge (null deletes a key), arrays replace whole.
func k8sMergePatch(path string, body any) (int, error) {
	return k8sDo("PATCH", path, "application/merge-patch+json", body, nil)
}

func k8sDo(method, path, contentType string, body any, out any) (int, error) {
	token, err := os.ReadFile(k8sSA + "/token")
	if err != nil {
		return 0, err
	}
	client := k8sClient()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, k8sAPIBase+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return readAPIReply(resp.StatusCode, resp.Status, data, out, false)
}

func k8sNamespace() string {
	ns, _ := os.ReadFile(k8sSA + "/namespace")
	return strings.TrimSpace(string(ns))
}

// k8sAPIHost is the API server as a dial address and as the name its
// certificate must carry, both read off k8sAPIBase so the exec handshake
// (k8sExec, a raw connection) and the REST calls (k8sDo) address one server.
// The scheme's default port is filled in, since a raw dial has no scheme to
// infer it from.
func k8sAPIHost() (addr, serverName string) {
	u, err := url.Parse(k8sAPIBase)
	if err != nil || u.Hostname() == "" {
		return "kubernetes.default.svc:443", "kubernetes.default.svc"
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return net.JoinHostPort(u.Hostname(), port), u.Hostname()
}

// k8sSignReceipt records WHO is parking, without disturbing WHAT was parked. A
// second session taking the same Service over inherits the duty of restoring it,
// so the owner is refreshed while the saved selector and ports stay exactly as
// they are: only the FIRST takeover ever saw the original, and re-saving would
// hand the way back to a Service that already points at an agent.
func k8sSignReceipt(raw, owner string, fresh k8sReceipt) (string, error) {
	r := fresh
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			// Unreadable: leave the only way back untouched rather than rewrite
			// it. The restore says the same thing when it gets there.
			return raw, nil
		}
	}
	r.Owner = owner
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// k8sReceiptOwner is the owner an annotation names, "" when there is no receipt,
// no owner, or nothing readable.
func k8sReceiptOwner(raw string) string {
	var r k8sReceipt
	if raw == "" || json.Unmarshal([]byte(raw), &r) != nil {
		return ""
	}
	return r.Owner
}

// k8sRepointPatch builds the merge patch that points an EXISTING Service at the
// agent — the ONE place both branches (a real workload taken over, and a plug
// Service reclaimed from a linger or a crash) build it, because they had drifted
// apart and only one of them was right.
//
// `selector: null` drops the selector outright, and that is the point: a selector
// names a ROLE (`app: plug` matches every replica of the agent) while the session
// serving the name lives in exactly ONE pod. At more than one replica the name
// then works for one request in N, which is not a slow name but a lottery. Without
// a selector the endpoints controller keeps its hands off and the Endpoints are
// ours to write (k8sPointAtSelf), naming the POD that holds the session.
//
// It also retires a whole class of failure this patch had to defend against. The
// reclaim branch used to write a bare {app: plug}, and since RFC 7386 MERGES maps,
// on a Service whose selector carried more than that key the result demanded
// app=plug AND app.kubernetes.io/name=<the workload>: no pod at all, zero
// endpoints, and a name that times out. Deleting the key cannot half-merge.
func k8sRepointPatch(pairs []portPair, ann map[string]any) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"annotations": ann},
		"spec": map[string]any{
			"selector": nil,
			"ports":    k8sPorts(pairs),
		},
	}
}

// plugSelectorMark is the label k8sSelectorFallback ADDS to a Service's selector
// to point it at the agent's own pods, on a cluster whose RBAC predates the
// endpoints grant.
const plugSelectorMarkKey, plugSelectorMarkValue = "app", "plug"

// withoutPlugMark removes that mark, and says whether there was one. It is the
// way back for a Service whose receipt is gone.
//
// The receipt annotation is how a takeover is normally undone, and it can be
// lost without the selector being restored with it: a GitOps controller
// reconciling the object drops annotations its chart does not declare, and then
// nothing in plug knows what the selector used to be. But the mark is OURS, and
// the fallback only ever ADDED it - so removing exactly that key returns the
// Service to the selector it had.
//
// It refuses a selector that is ONLY the mark, and that guard is not theoretical:
// the agent's own Service selects `app: plug` and nothing else. Stripping it
// there would leave an empty selector, which matches every pod in the namespace
// rather than none.
func withoutPlugMark(sel map[string]string) (map[string]string, bool) {
	if len(sel) < 2 || sel[plugSelectorMarkKey] != plugSelectorMarkValue {
		return sel, false
	}
	out := make(map[string]string, len(sel)-1)
	for k, v := range sel {
		if k != plugSelectorMarkKey {
			out[k] = v
		}
	}
	return out, true
}

// k8sReclaimOrphanSelector puts a Service back when its receipt is gone, which is
// the one case the restore cannot handle: no receipt, no known original, and a
// selector naming a pod that no longer exists - so no endpoints, no traffic, and
// a service that is simply down until somebody works out why by hand.
func k8sReclaimOrphanSelector(ns, name string, sel map[string]string) {
	clean, had := withoutPlugMark(sel)
	if !had {
		return
	}
	patch := map[string]any{"spec": map[string]any{"selector": selectorPatch(clean, sel)}}
	if _, err := k8sMergePatch("/api/v1/namespaces/"+ns+"/services/"+name, patch); err != nil {
		gcNote("Service %s/%s still points at this agent with no receipt to restore it from, and "+
			"removing that (%v) failed - it has no endpoints until its selector loses `%s: %s`",
			ns, name, err, plugSelectorMarkKey, plugSelectorMarkValue)
		return
	}
	gcNote("Service %s/%s was left pointing at this agent by a session that died, with no receipt "+
		"to restore it from - removed the `%s: %s` this agent had added, so its own pods answer it again",
		ns, name, plugSelectorMarkKey, plugSelectorMarkValue)
}

// k8sSelectorFallback puts the OLD shape back: a Service selecting the agent by
// label. It is what a cluster whose deployed RBAC predates the endpoints grant
// gets, and it is right there: that RBAC was written for the single replica the
// manifest deploys, where `app: plug` and "this pod" are the same pod.
//
// Answering an error instead would break a working deployment on nothing but an
// image upgrade: `plug update` moves the image and never the manifest, so an
// agent that self-updated would stop serving names until someone re-applied a
// YAML file. The gap is named at boot instead (k8sNoteEndpointsGrant), where a
// line on stderr is the container's log rather than the one line of protocol a
// verb is allowed to print.
func k8sSelectorFallback(ns, name string) error {
	patch := map[string]any{"spec": map[string]any{"selector": map[string]string{"app": "plug"}}}
	_, err := k8sMergePatch("/api/v1/namespaces/"+ns+"/services/"+name, patch)
	return err
}

// k8sUnroutable explains why an EXISTING Service cannot carry a plug name, or
// returns "" when it can. Two shapes cannot, and NEITHER fails at patch time:
//
//   - headless (clusterIP: None): there is no virtual IP, so the name resolves
//     straight to pod IPs and targetPort is never applied. A caller would reach
//     the agent pod on the CLUSTER port — where nothing listens, the session's
//     forward sitting on a port sshd allocated.
//   - type: ExternalName: a DNS alias elsewhere, carrying no endpoints and no
//     ports at all.
//
// Both patch cleanly and then time out, which is exactly how one real session
// spent 90s and 95 attempts blaming the cluster's scheduler. clusterIP is
// immutable, so there is no in-place fix to suggest: the Service goes, or the
// name does.
func k8sUnroutable(name, typ, clusterIP string) string {
	switch {
	case clusterIP == "None":
		return fmt.Sprintf("the Service %q is headless (clusterIP: None) — the name resolves straight to pod IPs "+
			"and targetPort is never applied, so plug cannot route a session through it. Delete it and let plug "+
			"create the name (kubectl delete service %s), or serve a different name", name, name)
	case typ == "ExternalName":
		return fmt.Sprintf("the Service %q is a type: ExternalName — a DNS alias carrying no endpoints and no ports, "+
			"so plug cannot route a session through it. Delete it and let plug create the name "+
			"(kubectl delete service %s), or serve a different name", name, name)
	}
	return ""
}

// k8sPorts renders the pairs as a Service's ports. The per-port name is
// REQUIRED by k8s as soon as there is more than one — a multi-port service
// (HTTP+SMTP+POP3 on one name) is exactly the case this serves.
func k8sPorts(pairs []portPair) []map[string]any {
	out := make([]map[string]any, 0, len(pairs))
	for _, pp := range pairs {
		c, _ := strconv.Atoi(pp.cluster)
		a, _ := strconv.Atoi(pp.agent)
		out = append(out, map[string]any{"name": k8sPortName(pp), "port": c, "targetPort": a})
	}
	return out
}

// k8sPortName is that name, in one place because the Endpoints must repeat it
// verbatim: k8s matches a Service port to an endpoint port BY NAME, and a
// mismatch is a name with no route rather than a rejected object.
//
// A taken-over Service keeps the name it already had (pp.name): an Ingress that
// names this port, and the ingress controller's own endpoint-to-port matching,
// both look it up by that name, so renaming it to "p<port>" left them with no
// backend while kube-proxy, which routes by number, still worked. That is the
// exact shape of a WebSocket that hangs in the browser while the name answers
// inside the cluster. A plug-created name has no prior name and gets "p<port>".
func k8sPortName(pp portPair) string {
	if pp.name != "" {
		return pp.name
	}
	return "p" + pp.cluster
}

// k8sNamedPairs fills each pair's port name from the Service being taken over,
// matching by port number, so k8sPorts and k8sEndpointsFor reproduce the name
// the Service already published rather than inventing "p<port>". A port the
// Service does not carry (or an unnamed one) keeps the fallback. rawPorts is the
// Service's spec.ports as read before the patch.
func k8sNamedPairs(pairs []portPair, rawPorts json.RawMessage) []portPair {
	var sp []struct {
		Name string `json:"name"`
		Port int    `json:"port"`
	}
	if len(rawPorts) == 0 || json.Unmarshal(rawPorts, &sp) != nil {
		return pairs
	}
	byPort := map[string]string{}
	for _, p := range sp {
		if p.Name != "" {
			byPort[strconv.Itoa(p.Port)] = p.Name
		}
	}
	out := make([]portPair, len(pairs))
	for i, pp := range pairs {
		pp.name = byPort[pp.cluster]
		out[i] = pp
	}
	return out
}

// k8sHasNamedPort reports whether any of a Service's ports carries a name -
// the shape the stale-slice split needs to bite (unnamed, plug names the port
// p<port> and the stale slice no longer matches).
func k8sHasNamedPort(rawPorts json.RawMessage) bool {
	var sp []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(rawPorts, &sp) != nil {
		return false
	}
	for _, p := range sp {
		if p.Name != "" {
			return true
		}
	}
	return false
}

// k8sSelfIP is THIS pod's address: what a served name must resolve to, and half
// of the identity its parking receipt is signed with.
//
// The manifest supplies it through the downward API, which is the only source
// that is certain. The fallback matters as much, because an agent linked into a
// gateway is deployed by whoever wrote THAT manifest and cannot demand a line in
// it: the source address the kernel would pick to reach the API server is this
// pod's address on the cluster network. `net.Dial` on UDP only binds a socket
// and sends nothing, and it needs no RBAC. KUBERNETES_SERVICE_HOST is an address
// the kubelet always sets, so the fallback does not depend on DNS either.
func k8sSelfIP() string {
	if ip := os.Getenv("PLUG_POD_IP"); ip != "" {
		return ip
	}
	api := firstNonEmpty(os.Getenv("KUBERNETES_SERVICE_HOST"), "kubernetes.default.svc")
	c, err := net.Dial("udp", net.JoinHostPort(api, "443"))
	if err != nil {
		return ""
	}
	defer c.Close()
	host, _, err := net.SplitHostPort(c.LocalAddr().String())
	if err != nil {
		return ""
	}
	return host
}

// k8sServiceFor is the Service a served name IS: no selector, and an annotation
// naming the pod that holds the session.
//
// A selector would name a role. `app: plug` matches every replica of the agent,
// while the forward carrying the name lives in exactly one pod, so the name would
// work for one request in N - not degraded, drawn by lot. What replaces it is
// k8sEndpointsFor, which names an address.
func k8sServiceFor(name, owner string, pairs []portPair) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name":   name,
			"labels": map[string]string{k8sManaged: "plug"},
			// The label says a plug Service; this says WHOSE, so a sibling
			// replica's boot gc can tell a live session's name from a crashed
			// session's leftover instead of sweeping both alike.
			"annotations": map[string]string{sessionOwnerLabel: owner},
		},
		"spec": map[string]any{"ports": k8sPorts(pairs)},
	}
}

// k8sEndpointsFor is what makes a selector-less Service reach exactly this pod:
// one address, and one port per exposure carrying the port the session's forward
// actually listens on. targetPort is not consulted for a Service without a
// selector, so the endpoint's own port is the whole routing decision.
//
// Deliberately unlabelled. The Service says whose the name is; an Endpoints
// object that outlives a takeover is simply adopted by the endpoints controller
// the moment the selector comes back, and a plug label on it would be one more
// thing to clean up for no one to read.
func k8sEndpointsFor(name, podIP string, pairs []portPair) map[string]any {
	ports := make([]map[string]any, 0, len(pairs))
	for _, pp := range pairs {
		a, _ := strconv.Atoi(pp.agent)
		ports = append(ports, map[string]any{"name": k8sPortName(pp), "port": a})
	}
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Endpoints",
		"metadata":   map[string]any{"name": name},
		"subsets": []map[string]any{{
			"addresses": []map[string]any{{"ip": podIP}},
			"ports":     ports,
		}},
	}
}

// k8sWriteEndpoints creates them, or replaces whatever is there: a previous
// session's, or the ones the endpoints controller wrote while the Service still
// had a selector. PUT rather than PATCH so no subset of a stale object survives.
func k8sWriteEndpoints(ns, name, podIP string, pairs []portPair) (int, error) {
	ep := k8sEndpointsFor(name, podIP, pairs)
	code, err := k8sAPI("POST", "/api/v1/namespaces/"+ns+"/endpoints", ep, nil)
	if code == 409 {
		return k8sAPI("PUT", "/api/v1/namespaces/"+ns+"/endpoints/"+name, ep, nil)
	}
	return code, err
}

// k8sPointAtSelf finishes a serve: the name now exists, and this is what makes
// it reach THIS pod. Only two things send it to the old selector shape - no
// address to publish, and no grant to publish it with - and both are a
// deployment that predates this, never a cluster refusing the write. A real
// failure stops the serve, because a name that resolves to nothing is the one
// outcome worse than no name.
func k8sPointAtSelf(ns, name, podIP string, pairs []portPair) {
	if podIP != "" {
		code, err := k8sWriteEndpoints(ns, name, podIP, pairs)
		switch endpointsOutcome(code, err) {
		case endpointsDone:
			k8sDropControllerSlices(ns, name)
			return
		case endpointsFatal:
			answer("error: pointing %q at this agent (writing its endpoints): %v", name, err)
		}
	}
	if err := k8sSelectorFallback(ns, name); err != nil {
		answer("error: pointing %q at this agent: %v", name, err)
	}
}

// k8sDropControllerSlices removes, for a Service plug has just pointed at
// itself, the EndpointSlices Kubernetes' own controller had built for it
// while it still had a selector. Without a selector that controller STOPS
// touching the Service - it neither updates nor deletes its slices - while
// the mirroring controller derives a fresh slice from the Endpoints plug
// writes. kube-proxy routes over every slice of the Service, so a taken-over
// name then split its traffic: one request to the agent, the next to the
// deployed pod, still running (plug leaves it up on purpose, env-of reads
// it). From 2.12.0, where the selector-less shape came in, to 2.20.0: half of
// every takeover on a cluster with the endpoints grant went to the workload.
// A name plug CREATES never had a controller slice, which is the case the
// old comment in plug-k8s.yaml described, and the only one it was right for.
//
// After the selector is gone, never before: with a selector still on the
// Service the controller would rebuild what was deleted. At restore nothing
// is needed: the selector comes back, the controller creates its slice from
// the pods again, and the mirroring controller withdraws its own.
//
// Needs `endpointslices` delete under discovery.k8s.io (plug-k8s.yaml). A
// cluster whose RBAC predates it is not failed - the takeover still works
// for half the requests, which beats not at all - and the gap is named at
// boot and to doctor (k8sEndpointSlicesGranted), where someone can act on it.
func k8sDropControllerSlices(ns, name string) {
	_, _ = k8sAPI("DELETE", "/apis/discovery.k8s.io/v1/namespaces/"+ns+"/endpointslices?labelSelector="+
		url.QueryEscape(k8sControllerSlicesOf(name)), nil, nil)
}

// k8sControllerSlicesOf is the selector for the slices Kubernetes' controller
// (not the mirroring one, not plug) built for a Service.
func k8sControllerSlicesOf(name string) string {
	return "kubernetes.io/service-name=" + name + ",endpointslice.kubernetes.io/managed-by=endpointslice-controller.k8s.io"
}

// k8sEndpointSlicesGranted probes the right without deleting anything: a
// collection delete whose selector matches no slice answers 200 with the
// right and 403 without it.
func k8sEndpointSlicesGranted(ns string) bool {
	code, _ := k8sAPI("DELETE", "/apis/discovery.k8s.io/v1/namespaces/"+ns+"/endpointslices?labelSelector="+
		url.QueryEscape("kubernetes.io/service-name=plug-endpointslices-grant-probe"), nil, nil)
	return code != 403
}

// k8sParkedNamesDoubled lists the parked Services (receipt present) that
// still carry a controller-built slice beside plug's: the split-traffic state
// above, on a session that started before this agent (or before its RBAC)
// could remove it. The sweep repairs them; doctor reports them.
func k8sParkedNamesDoubled(ns string) []string {
	var svcs struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/services", nil, &svcs); err != nil || code != 200 {
		return nil
	}
	var out []string
	for _, s := range svcs.Items {
		if s.Metadata.Annotations[k8sParkedAnn] == "" {
			continue
		}
		var slices struct {
			Items []json.RawMessage `json:"items"`
		}
		if code, err := k8sAPI("GET", "/apis/discovery.k8s.io/v1/namespaces/"+ns+"/endpointslices?labelSelector="+
			url.QueryEscape(k8sControllerSlicesOf(s.Metadata.Name)), nil, &slices); err == nil && code == 200 && len(slices.Items) > 0 {
			out = append(out, s.Metadata.Name)
		}
	}
	return out
}

// k8sLingerName keeps a plug-created Service resolving while nobody serves the
// name: the linger stamp starts the grace, the owner annotation goes (a
// lingering name belongs to nobody), and so do the Endpoints, so the name
// REFUSES connections like any stopped service instead of swallowing them
// until they time out. The ClusterIP, which every caller cached, stays, and a
// serve within the grace takes the Service over in place (see k8sServe's 409
// path). Shared by unserve and by the boot sweep, which reach the same state
// from different directions: a session that said goodbye, and one that
// stopped answering.
func k8sLingerName(ns, name string) error {
	patch := map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		lingerLabel:       lingerStamp(),
		sessionOwnerLabel: nil,
	}}}
	if _, err := k8sMergePatch("/api/v1/namespaces/"+ns+"/services/"+name, patch); err != nil {
		return err
	}
	_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/endpoints/"+name, nil, nil)
	return nil
}

// k8sDropName removes a plug-created name whole. The endpoints controller sweeps
// an Endpoints object whose Service is gone, but only once it notices; deleting
// both here means the name never survives its Service even for a moment. Safe
// because it is only ever called for a Service labelled plug-managed, whose
// Endpoints of the same name are this agent's own.
func k8sDropName(ns, name string) {
	_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/services/"+name, nil, nil)
	_, _ = k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/endpoints/"+name, nil, nil)
}

// k8sEndpointsGranted reports whether this agent may write the Endpoints of the
// names it creates. A GET on a name nothing uses separates "may not touch
// endpoints" (403) from "there is none" (404): one call, and no object created
// to find out.
//
// Split out of the boot note so `info` can answer it too. The boot log is where
// the person who applied the manifest is looking; it is NOT where the developer
// whose service just went quiet is looking, and that gap is what let a cluster
// run for a month on the fallback without anyone knowing.
func k8sEndpointsGranted(ns string) bool {
	code, _ := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/endpoints/plug-endpoints-grant-probe", nil, nil)
	return code != 403
}

// k8sGrantProbe is one field of the RBAC report `info` gives `plug doctor`:
// the rules of deploy/plug-k8s.yaml it vouches for, as "resource:verb"
// (group-qualified outside the core group), and how it tells them granted.
// A probe tries one call that creates nothing, and a 403 is the answer.
//
// It vouches for every verb the Role grants with the one it tries: a Role is
// applied whole, so the gap a probe exists to catch is a Role older than the
// agent, where a rule, or the verbs a later version added to it, are absent
// together. The test beside it reads the Role and fails on any rule no probe
// vouches for, which is how the live mount's rules went unchecked from
// 2.20.0 on: they were added without a probe, and nothing said so.
type k8sGrantProbe struct {
	field   string
	vouches []string
	granted func(ns string) bool
}

var k8sGrantProbes = []k8sGrantProbe{
	{field: "endpoints", granted: k8sEndpointsGranted,
		vouches: []string{"endpoints:get", "endpoints:create", "endpoints:update", "endpoints:delete"}},
	{field: "exec", granted: k8sExecGranted,
		vouches: []string{"pods:get", "pods:list", "pods/exec:get", "pods/exec:create"}},
	// Whether a takeover can remove the slice Kubernetes built for the
	// deployed pod, else half the traffic still reaches it.
	{field: "endpointslices", granted: k8sEndpointSlicesGranted,
		vouches: []string{"discovery.k8s.io/endpointslices:list", "discovery.k8s.io/endpointslices:deletecollection"}},
	{field: "mount", granted: k8sMountGranted,
		vouches: []string{"pods:create", "pods:delete", "persistentvolumeclaims:get"}},
	// Whether a -s takes the workload's own place, a StatefulSet's included.
	{field: "standin", granted: k8sStandinGranted,
		vouches: []string{"apps/deployments:get", "apps/deployments:list", "apps/deployments:patch",
			"apps/statefulsets:get", "apps/statefulsets:list", "apps/statefulsets:patch"}},
}

// k8sUnprobed are the rules whose absence is already said where it bites,
// so a probe would add nothing: without services the agent refuses to start,
// as an agent that admits by approval does without its roster's Secret.
var k8sUnprobed = []string{
	"services:get", "services:list", "services:create", "services:delete", "services:update", "services:patch",
	"secrets:get", "secrets:patch",
}

// k8sMountGranted covers what the live mount needs: creating and deleting
// its helper pod, and reading the workload's claim. The create is a dry run
// of a pod with no containers: authorised, the server refuses it as invalid
// (422) and stores nothing; not, it answers 403 before looking at it. The
// delete runs dry too, so a pod that happened to carry the probe's name stays.
//
// Only the RBAC's own 403 counts: an admission plugin that runs before the
// validation, OpenShift's SCC among them, may refuse that pod with a 403 of
// its own ("unable to validate against any security context constraint"),
// which says nothing of the Role.
func k8sMountGranted(ns string) bool {
	probe := "plug-mount-grant-probe"
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": probe}}
	if rbacDenied(k8sAPI("POST", "/api/v1/namespaces/"+ns+"/pods?dryRun=All", pod, nil)) {
		return false
	}
	if rbacDenied(k8sAPI("DELETE", "/api/v1/namespaces/"+ns+"/pods/"+probe+"?dryRun=All", nil, nil)) {
		return false
	}
	return !rbacDenied(k8sAPI("GET", "/api/v1/namespaces/"+ns+"/persistentvolumeclaims/"+probe, nil, nil))
}

// rbacDenied is a refusal by the authorizer, whose message always reads
// `<user> cannot <verb> resource "<resource>"`.
func rbacDenied(code int, err error) bool {
	return code == 403 && err != nil && strings.Contains(err.Error(), "cannot ")
}

// k8sStandinGranted patches a StatefulSet that does not exist, the rule an
// older Role lacks: 404 with the right, 403 without.
func k8sStandinGranted(ns string) bool {
	return !rbacDenied(k8sMergePatch("/apis/apps/v1/namespaces/"+ns+"/statefulsets/plug-standin-grant-probe", map[string]any{}))
}

// k8sExecGranted is the same probe for pods/exec: a POST on the exec subresource
// of a pod that does not exist answers 404 when the right is there and 403 when
// it is not, and creates nothing either way. (SubjectAccessReview would be the
// textbook way; it needs a right of its own that the manifest does not grant.)
func k8sExecGranted(ns string) bool {
	// GET, the verb a WebSocket upgrade is evaluated as; a POST would test
	// `create`, which is not the one the agent's exec needs.
	code, _ := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods/plug-exec-grant-probe/exec?command=true", nil, nil)
	return code != 403
}

// k8sNoteEndpointsGrant says, once per boot and in the container's log, that this
// agent will fall back to the old selector shape. A verb cannot say it: its
// stdout and stderr are merged into the one line the CLI reads as the answer, so
// a warning there would BE the answer. Boot is the other moment the agent runs
// code, and it is where the person who applied the manifest is looking. Called
// from gc (the boot sweep) only: it costs three RBAC probes, one of them a
// collection delete, and the periodic sweep must not pay them every minute.
func k8sNoteEndpointsGrant(ns string) {
	if k8sSelfIP() == "" {
		gcNote("this pod's address is unknown, so a served name will select every agent replica by " +
			"label instead of naming this pod - right at one replica, a lottery past it. Re-apply " +
			"deploy/plug-k8s.yaml, or set PLUG_POD_IP from the downward API (status.podIP)")
		return
	}
	if !k8sEndpointsGranted(ns) {
		gcNote("the deployed RBAC predates the endpoints grant, so a served name will select every agent " +
			"replica by label instead of naming this pod - right at one replica, a lottery past it. " +
			"Re-apply deploy/plug-k8s.yaml")
		return
	}
	if !k8sEndpointSlicesGranted(ns) {
		gcNote("the deployed RBAC predates the endpointslices grant, so a TAKEN-OVER Service keeps the " +
			"slice Kubernetes built for its pod beside plug's: half of its requests will still reach " +
			"the deployed workload. Re-apply deploy/plug-k8s.yaml")
	}
}

func k8sServe(name string, pairs []portPair) {
	ns := k8sNamespace()
	sweepExpiredK8sLingers(ns)
	podIP := k8sSelfIP()
	owner := sessionOwner(podIP, pairs)
	svc := k8sServiceFor(name, owner, pairs)
	code, err := k8sAPI("POST", "/api/v1/namespaces/"+ns+"/services", svc, nil)
	switch {
	case err == nil:
		k8sPointAtSelf(ns, name, podIP, pairs)
		answer("dynamic")
	case code == 403:
		// No RBAC → the opt-in was never applied, so it cannot create the name.
		answer("error: the agent may not manage Services in namespace %s — apply the RBAC (deploy/plug-k8s.yaml)", ns)
	case code == 409:
		// The name exists. A previous plug session's leftover is replaced; a REAL
		// Service keeps its name — unless takeover, which repoints it at the agent
		// for the session (its endpoints and ports), receipt in an annotation on
		// itself.
		var existing struct {
			Metadata struct {
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				Selector  map[string]string `json:"selector"`
				Ports     json.RawMessage   `json:"ports"`
				Type      string            `json:"type"`
				ClusterIP string            `json:"clusterIP"`
			} `json:"spec"`
		}
		_, gerr := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/services/"+name, nil, &existing)
		// A Service plug cannot route THROUGH is refused here, in the millisecond
		// the agent already holds the object — not 90 seconds later as a timeout
		// the caller has to interpret. Repointing one SUCCEEDS (selector and ports
		// patch cleanly) and yields a name that answers nobody: the worst of both,
		// since the deployed workload is parked and the replacement never carries
		// traffic. Checked before the ownership split, so it covers a takeover and
		// a stale plug Service alike.
		if gerr == nil {
			if why := k8sUnroutable(name, existing.Spec.Type, existing.Spec.ClusterIP); why != "" {
				answer("error: %s", why)
			}
		}
		if gerr != nil || existing.Metadata.Labels[k8sManaged] != "plug" {
			if gerr == nil {
				// The Service in front of the agent itself: refused before
				// anything else, and only without a receipt, since a receipt
				// makes it a parked workload whose selector was repointed at the
				// agent by an earlier session (the fallback shape), not the
				// agent's own.
				if existing.Metadata.Annotations[k8sParkedAnn] == "" && k8sSelectsAgent(existing.Spec.Selector, k8sAgentPodLabels()) {
					answer("error: the Service %q selects this agent's own pods (it is the Service in front of the agent): "+
						"plug cannot park the agent that serves the session. Serve a different name", name)
				}
				// A REAL Service, and it may already be parked by a session that
				// is still serving it from another pod: taking it over now would
				// leave that session's name pointing here, and the workload parked
				// twice over. The receipt says whose it is; the address says
				// whether that is still true.
				if own := k8sReceiptOwner(existing.Metadata.Annotations[k8sParkedAnn]); own != owner && sessionLive(own) {
					answer(nameHeldRefusal, name, heldBy(name, ownerPort(own)))
				}
				// What the receipt saves as "original" must not include this agent's
				// own mark. Taking over a Service orphaned by an earlier session -
				// repointed, receipt lost - would otherwise record the repointed
				// selector as the way home, and every restore after that would put
				// the breakage back.
				original, _ := withoutPlugMark(existing.Spec.Selector)
				receipt, rerr := k8sSignReceipt(existing.Metadata.Annotations[k8sParkedAnn], owner,
					k8sReceipt{Selector: original, Ports: existing.Spec.Ports})
				if rerr != nil {
					answer("error: recording %q's original spec: %v", name, rerr)
				}
				// Keep the Service's own port names so an Ingress that references
				// them still resolves a backend (see k8sPortName).
				named := k8sNamedPairs(pairs, existing.Spec.Ports)
				patch := k8sRepointPatch(named, map[string]any{k8sParkedAnn: receipt, sessionOwnerLabel: owner})
				if _, perr := k8sMergePatch("/api/v1/namespaces/"+ns+"/services/"+name, patch); perr != nil {
					answer("error: parking the Service %q (repointing it at the agent): %v", name, perr)
				}
				k8sPointAtSelf(ns, name, podIP, named)
				// The one thing this agent cannot fix by itself, said where it
				// bites: without the endpointslices grant the slice Kubernetes
				// built for the deployed pod stays, and a Service with NAMED
				// ports then splits its requests (see k8sDropControllerSlices).
				// A third word on the line; a client that does not know it
				// reads the first two as before.
				if k8sHasNamedPort(existing.Spec.Ports) && podIP != "" && !k8sEndpointSlicesGranted(ns) {
					answer("dynamic parked split")
				}
				answer("dynamic parked")
			}
			answer("error: the Service %q exists but plug cannot read it — remove it, or grant the agent access: kubectl delete service %s", name, name)
		}
		// It's ours, but "ours" may be ANOTHER LIVE SESSION's, and with more than
		// one agent replica that session is not necessarily in this pod. The
		// annotation names the pod holding it and the port its forward answers on:
		// if that address answers, the name is taken. A dead one is a crashed
		// session's leftover, replaced.
		//
		// The port alone was the question while `app: plug` was the answer to
		// every name, and a Service an older agent created still carries nothing
		// else: fall back to dialling it here, which is exactly as far as that
		// Service's own single replica could see.
		if own := existing.Metadata.Annotations[sessionOwnerLabel]; own != "" {
			if sessionLive(own) {
				answer(nameHeldRefusal, name, heldBy(name, ownerPort(own)))
			}
		} else if tp := k8sTargetPort(existing.Spec.Ports); tp != "" && !ownsAgentPort(pairs, tp) && agentPortLive(tp) {
			// Not when the port is one of THIS caller's: a session re-arming
			// after an agent restart has its forwards open before it asks for
			// the name, and the agent hands out ports afresh after a restart,
			// so the Service's old target port can be the caller's own new
			// one. Probing it would find the caller alive and refuse the
			// caller its own name.
			answer(nameHeldRefusal, name, heldBy(name, tp))
		}
		// Take it over IN PLACE — never delete-and-recreate. The ClusterIP is
		// handed out at creation and it is what every caller cached: patching
		// ports and endpoints (and clearing any linger stamp) keeps it, whether
		// this Service was left lingering by a clean unserve or orphaned by a
		// crash. Only if the patch itself fails do we fall back to the old
		// replace, reporting the real cause.
		// Keep whatever names the Service already carries (a plug Service's own
		// "p<port>", or an original name if this reclaims a takeover): same rule
		// as the park above, one Ingress-safe path for both.
		named := k8sNamedPairs(pairs, existing.Spec.Ports)
		patch := k8sRepointPatch(named, map[string]any{lingerLabel: nil, sessionOwnerLabel: owner})
		if _, perr := k8sMergePatch("/api/v1/namespaces/"+ns+"/services/"+name, patch); perr != nil {
			k8sDropName(ns, name)
			if _, rerr := k8sAPI("POST", "/api/v1/namespaces/"+ns+"/services", svc, nil); rerr != nil {
				answer("error: re-provisioning the Service %q failed (a stale plug Service was removed): %v", name, rerr)
			}
		}
		k8sPointAtSelf(ns, name, podIP, named)
		answer("dynamic")
	default:
		answer("error: %v", err)
	}
}

// k8sWorkloadSelector is what finds the pods behind <name>: the Service's own
// selector, or, when the Service is parked (it points at the agent then), the
// ORIGINAL selector its receipt saved. An empty selector with a nil error is a
// Service that selects nothing and whose receipt names nothing either. One
// lookup for env-of and the mounts, which used to carry three copies
// of it.
func k8sWorkloadSelector(ns, name string) (sel map[string]string, code int, err error) {
	var svc struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Selector map[string]string `json:"selector"`
		} `json:"spec"`
	}
	code, err = k8sAPI("GET", "/api/v1/namespaces/"+ns+"/services/"+name, nil, &svc)
	if err != nil || code != 200 {
		if err == nil {
			err = fmt.Errorf("the API answered %d", code)
		}
		return nil, code, err
	}
	sel = svc.Spec.Selector
	if raw := svc.Metadata.Annotations[k8sParkedAnn]; raw != "" {
		var r k8sReceipt
		if json.Unmarshal([]byte(raw), &r) == nil && len(r.Selector) > 0 {
			sel = r.Selector
		}
	}
	return sel, code, nil
}

// k8sWorkloadPod is the sliver of a pod the readers of a workload need: its
// name and phase, the node it runs on, its volumes, and per container the
// name, the environment and the mounts.
type k8sWorkloadPod struct {
	Metadata struct {
		Name              string `json:"name"`
		DeletionTimestamp string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
	Spec struct {
		NodeName   string      `json:"nodeName"`
		Volumes    []k8sVolume `json:"volumes"`
		Containers []struct {
			Name string `json:"name"`
			Env  []struct {
				Name      string          `json:"name"`
				Value     string          `json:"value"`
				ValueFrom json.RawMessage `json:"valueFrom"`
			} `json:"env"`
			VolumeMounts []k8sMount `json:"volumeMounts"`
		} `json:"containers"`
	} `json:"spec"`
}

// k8sPodsSelected lists the pods a selector matches.
func k8sPodsSelected(ns string, sel map[string]string) ([]k8sWorkloadPod, int, error) {
	var pods struct {
		Items []k8sWorkloadPod `json:"items"`
	}
	code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/pods?labelSelector="+url.QueryEscape(labelSelector(sel)), nil, &pods)
	if err != nil || code != 200 {
		if err == nil {
			err = fmt.Errorf("the API answered %d", code)
		}
		return nil, code, err
	}
	// Those that are leaving last: a caller takes the first that runs, and one
	// being replaced is still running for the length of its grace period.
	slices.SortStableFunc(pods.Items, func(a, b k8sWorkloadPod) int {
		return strings.Compare(a.Metadata.DeletionTimestamp, b.Metadata.DeletionTimestamp)
	})
	return pods.Items, code, nil
}

// k8sRestoreParked undoes a takeover on one Service: re-patch its original
// selector+ports from the receipt annotation, and drop the annotation. Reports
// whether the Service was parked at all.
//
// The Endpoints this agent wrote are left where they are. Restoring the selector
// hands them straight back to the endpoints controller, which adopts the object
// by name and rewrites it with the workload's own pods; deleting them ourselves
// would only add a gap for the controller to fill.
func k8sRestoreParked(ns, name string, ann map[string]string, current map[string]string) (bool, error) {
	raw := ann[k8sParkedAnn]
	if raw == "" {
		return false, nil
	}
	var r k8sReceipt
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return true, fmt.Errorf("unreadable parking receipt on %q: %v", name, err)
	}
	patch := map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{k8sParkedAnn: nil, sessionOwnerLabel: nil}},
		"spec": map[string]any{
			"selector": selectorPatch(r.Selector, current),
			"ports":    r.Ports,
		},
	}
	if _, err := k8sMergePatch("/api/v1/namespaces/"+ns+"/services/"+name, patch); err != nil {
		return true, err
	}
	return true, nil
}

func k8sUnserve(name string) {
	ns := k8sNamespace()
	if was, err := k8sUnserveStandin(ns, name); err != nil {
		answer("error: putting back the workload behind %q: %v", name, err)
	} else if was {
		answer("ok")
	}
	var existing struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Selector map[string]string `json:"selector"`
		} `json:"spec"`
	}
	if code, err := k8sAPI("GET", "/api/v1/namespaces/"+ns+"/services/"+name, nil, &existing); err != nil {
		// ONLY an absent Service means "nothing to drop". Any other failure —
		// 500, timeout, RBAC revoked mid-session — must not read as success: a
		// Service this session PARKED (selector repointed at the agent) would
		// stay repointed at a dead forward while the CLI reports the name
		// released, and nothing would restore it until the agent's boot gc.
		if code == 404 {
			answer("ok")
		}
		answer("error: reading the Service %q to release it: %v — anything this session parked is still parked", name, err)
	}
	if existing.Metadata.Labels[k8sManaged] == "plug" {
		// Ours: the plug-created Service LINGERS instead of dying — its
		// ClusterIP is what every caller cached (600s TTL, Docker and CoreDNS
		// alike), and a relaunch takes it over in place. See the linger block
		// by restoreServiceParked. Reaped by gc/serve once the grace passes.
		//
		// Its Endpoints go, and the owner annotation with them: a lingering name
		// belongs to nobody, and a Service with no endpoints REFUSES connections
		// where one still naming a pod that has moved on would swallow them until
		// they time out. That refusal is the behaviour the linger promises, "still
		// resolving, refusing connections like any stopped service".
		if err := k8sLingerName(ns, name); err != nil {
			answer("error: %v", err)
		}
		answer("ok")
	}
	// A REAL Service we parked (takeover): restore it from its receipt.
	if _, err := k8sRestoreParked(ns, name, existing.Metadata.Annotations, existing.Spec.Selector); err != nil {
		answer("error: restoring the Service %q: %v", name, err)
	}
	answer("ok") // restored, or never ours to begin with
}

// k8sServiceRec is a Service as the list endpoint reports it: what the sweep
// and the serve-time reap read.
type k8sServiceRec struct {
	Metadata struct {
		Name        string            `json:"name"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Selector map[string]string `json:"selector"`
		Ports    json.RawMessage   `json:"ports"`
	} `json:"spec"`
}

// k8sServices lists the namespace's Services matching selector, all of them
// when it is empty.
func k8sServices(ns, selector string) ([]k8sServiceRec, error) {
	path := "/api/v1/namespaces/" + ns + "/services"
	if selector != "" {
		path += "?labelSelector=" + url.QueryEscape(selector)
	}
	var list struct {
		Items []k8sServiceRec `json:"items"`
	}
	_, err := k8sAPI("GET", path, nil, &list)
	return list.Items, err
}

// k8sGC sweeps the namespace's Services: the plug-created ones (label) whose
// session is gone are set to linger or reaped, the REAL ones a session parked
// (receipt annotation) are restored. One un-filtered list serves both. The
// rules are the sweep's (sweep.go); what is here is how a Service reads and
// acts.
//
// k8sNoteEndpointsGrant is NOT called here any more: this runs every minute
// (sweepOrchestrators), and the note belongs to boot (gc), as it says.
func k8sGC() {
	ns := k8sNamespace()
	k8sSweepStandins(ns, time.Now())
	sweep(func() []sweepItem {
		list, err := k8sServices(ns, "")
		if err != nil {
			gcNote("cannot list Services in %s (%v): leftovers from crashed sessions were NOT swept", ns, err)
			return nil
		}
		return k8sServiceItems(ns, list)
	})
}

// sweepExpiredK8sLingers is the serve-time reap, Swarm's twin: the lingering
// Services past their grace, and nothing else (see sweepExpiredServiceLingers).
func sweepExpiredK8sLingers(ns string) {
	sweep(lingering(func() []sweepItem {
		list, err := k8sServices(ns, k8sManaged+"=plug")
		if err != nil {
			return nil
		}
		return k8sServiceItems(ns, list)
	}))
}

// k8sServiceItems is the Services as the sweep sees them: two kinds, told
// apart by the label.
func k8sServiceItems(ns string, list []k8sServiceRec) []sweepItem {
	items := make([]sweepItem, 0, len(list))
	for _, s := range list {
		name, ann, sel, ports := s.Metadata.Name, s.Metadata.Annotations, s.Spec.Selector, s.Spec.Ports
		if s.Metadata.Labels[k8sManaged] == "plug" {
			// A plug-created name. The label says "a plug Service", never "MY
			// plug Service". With one agent that was the same sentence; with a
			// replica booting beside three that are serving, it is the
			// difference between sweeping this pod's leftovers and cutting a
			// colleague's session off mid-request. Without an owner (this pod
			// never learnt its address) the port is asked, as the serve path
			// asks it: see k8sServiceSessionLive.
			items = append(items, sweepItem{
				stamp: ann[lingerLabel],
				live: func() bool {
					return k8sServiceSessionLive(ann[sessionOwnerLabel], k8sTargetPort(ports), sessionLive, agentPortLive)
				},
				drop: func() { k8sDropName(ns, name) },
				// A session that does not answer is not a session that is gone.
				// The commonest reason a boot sweep finds owners that do not
				// answer is that the agent itself just restarted: the owner is
				// this pod's previous address, and the session is ten seconds
				// away from reconnecting and re-arming the name. Deleting here
				// handed that re-arm a fresh ClusterIP, and every caller that had
				// cached the old one (CoreDNS TTL, connection pools) lost it.
				// Linger instead, exactly as a clean unserve does: the address
				// stays, the endpoints go (so the name refuses connections rather
				// than swallowing them), and the re-arm takes the Service over in
				// place. Nobody comes back within the grace: the next sweep drops
				// it, by the linger rule.
				retire: func() {
					if err := k8sLingerName(ns, name); err != nil {
						gcNoteOnce("k8s-linger:"+name, "Service %s/%s: its session does not answer and it could not be set to linger (%v); dropping it", ns, name, err)
						k8sDropName(ns, name)
					}
				},
			})
			continue
		}
		// A REAL Service, parked or not. Restoring it is no longer reserved to
		// the agent that parked it: the receipt names its owner, and an owner
		// that no longer answers is gone for good (scaled down, rescheduled,
		// replaced), so the workload it left parked is anyone's to put back.
		// One that still answers is serving right now, and used to be restored
		// from under itself by any sibling that happened to boot. It is never
		// dropped: restored in place, it stays what it was.
		key := "k8s:" + ns + "/" + name
		items = append(items, sweepItem{
			key:  key,
			live: func() bool { return sessionLive(k8sReceiptOwner(ann[k8sParkedAnn])) },
			// Serving right now: make sure it is the only one answering. A
			// session parked by an agent that did not yet drop the controller's
			// slice (or could not, RBAC) is repaired here, within the minute.
			serving: func() { k8sDropControllerSlices(ns, name) },
			// No receipt means there is nothing to restore FROM, which used to
			// end the matter and leave a repointed Service down for good. It
			// only ends the restore: a selector still carrying this agent's mark
			// is an orphan of a session that died, and that much can be undone
			// without a receipt.
			//
			// A restore that FAILS is said, once per Service and per boot: the
			// error used to be dropped, so an unreadable receipt, or a patch the
			// API refused, left the Service pointing at a dead session every
			// minute for ever, with nothing in the log naming it. The receipt
			// stays (nothing here removes it), so the next sweep retries.
			restore: func() (string, error) {
				parked, err := k8sRestoreParked(ns, name, ann, sel)
				switch {
				case err != nil:
					return "", fmt.Errorf("Service %s/%s stays parked, pointing at a session that no longer answers: %v "+
						"- the sweep retries every minute; its receipt is the %s annotation", ns, name, err, k8sParkedAnn)
				case parked:
					return fmt.Sprintf("Service %s/%s restored, after an earlier failure", ns, name), nil
				}
				k8sReclaimOrphanSelector(ns, name, sel)
				return "", nil
			},
		})
	}
	return items
}

// k8sClient is the API client, built once.
//
// It used to be rebuilt on every call, and the cost is not the allocation: a
// fresh Transport keeps no connections, so every call to the API server paid a
// full TLS handshake. The agent talks to that server on every serve, every
// unserve, every boot sweep and every repoint, several times each.
//
// The TOKEN is deliberately still read per call, above: the kubelet rotates it
// and a cached one stops working mid-session. The CA does not rotate on that
// timescale, and when it does the pod is restarted with it.
var k8sClient = sync.OnceValue(func() *http.Client {
	return &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: k8sTLSConfig()},
	}
})

// k8sTLSConfig is what both the REST client above and the exec handshake
// (k8sExecDial, a raw connection) trust: the ServiceAccount's CA, read once.
// The exec path used to read and parse it again on every exec.
var k8sTLSConfig = sync.OnceValue(func() *tls.Config {
	pool := x509.NewCertPool()
	if ca, err := os.ReadFile(k8sSA + "/ca.crt"); err == nil {
		pool.AppendCertsFromPEM(ca)
	}
	return &tls.Config{RootCAs: pool}
})
