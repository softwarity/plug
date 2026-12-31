package agent

import (
	"bufio"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// doEnvOf answers the environment of the workload under <name>, as "KEY=VALUE"
// lines: the one this session parked, or, for --env-of, any deployed one, read
// where it runs (the collectors below find a running workload by its name and
// a parked one by its receipt). Nothing there, or nothing readable, answers an
// empty body: the client then runs the command with the caller's environment
// alone, which is what every version before this one did. A refusal that
// names the missing right goes on stdout through envNote, so the session
// prints it once and goes on.
// doEnvOf answers as KEY=VALUE records plus "# " notes. nul picks the wire
// format: the newline-delimited legacy form (env-of), and the NUL-delimited
// form (env-ofz) that carries a MULTI-LINE value whole - a CA in PEM, a config
// blob - where the legacy form truncated it at the first newline, because the
// record separator and a value's own newline were the same byte. NUL cannot
// occur in an environment value (it terminates the C string) nor in a note, so
// it separates records unambiguously. A client too old to know env-ofz gets
// "unknown command" and falls back to env-of, its multi-line limitation intact.
func doEnvOf(cmd []string, nul bool) {
	if len(cmd) != 2 || !nameRe.MatchString(cmd[1]) {
		answer("error: usage: env-of <name>")
	}
	name := cmd[1]
	var raw []string
	switch {
	case k8sAvailable():
		raw = k8sEnvOf(k8sNamespace(), name)
	case dockerAvailable():
		raw = dockerEnvOf(name)
	}
	answer("%s", formatEnvReply(envLines(raw), envNotes, nul))
}

// formatEnvReply frames the entries and notes for the wire. env-ofz: records
// separated by NUL, the notes as "# " records first, then KEY=VALUE - a byte a
// value can never contain, so a value with a newline survives. env-of: the
// legacy newline form, notes each on their own "# " line then the entries, and
// the reason a multi-line value is cut at its first newline there.
func formatEnvReply(entries, notes []string, nul bool) string {
	if nul {
		recs := make([]string, 0, len(notes)+len(entries))
		for _, n := range notes {
			recs = append(recs, "# "+n)
		}
		recs = append(recs, entries...)
		return strings.Join(recs, "\x00")
	}
	// One line a record, and that is the whole grammar a plug from before
	// env-ofz reads: what follows a line break inside a value would be read as
	// a variable of its own, or as a note. So each record stops at its first.
	firstLine := func(s string) string {
		if i := strings.IndexAny(s, "\r\n"); i >= 0 {
			return s[:i]
		}
		return s
	}
	var b strings.Builder
	for _, n := range notes {
		b.WriteString("# " + firstLine(n) + "\n")
	}
	for i, e := range entries {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(firstLine(e))
	}
	return b.String()
}

// envNote is how a collector explains itself: a "# " record among the answer.
// COLLECTED, not printed, because the NUL form emits notes and entries in one
// framed reply; the legacy form prints them just before the entries. Each verb
// runs in its own process, so this package-level slice holds one command's
// notes and no other's. stdout, never stderr - the client reads the verb over
// an SSH session whose two streams are merged, so a note on stderr would land
// inside the variables and be read as one.
var envNotes []string

func envNote(format string, a ...any) { envNotes = append(envNotes, fmt.Sprintf(format, a...)) }

// dockerEnvOf reads Config.Env of the containers the name resolves to, which
// docker hands back already resolved (Compose has substituted its ${VAR} and
// env_file by then), merged over the image's own ENV, and for a STOPPED
// container too - the parked one. No exec, so a distroless image is read the
// same. On Swarm the service spec carries the service's own list and the
// image's is merged under it (swarmEnvOf). Secrets are not in either: Swarm
// mounts them under /run/secrets, and that is where they stay (served by the share).
func dockerEnvOf(name string) []string {
	self, err := dockerSelf()
	if err != nil {
		return nil
	}
	if self.service != "" && swarmManager() {
		if own := swarmWorkloadOwner(name, self); own != nil {
			if env, ok := swarmEnvOf(name, own); ok {
				return env
			}
		}
	}
	// Containers: the ones the name resolves to. nameOwners lists RUNNING ones,
	// and the one this session parked is stopped: its id is in the receipt the
	// signpost carries, which is how the teardown finds it to start it again.
	// A Compose container is not named after its service (project-svc-1), so
	// the name itself finds nothing; the receipt is what finds it.
	var out []string
	seen := map[string]bool{}
	var left []string
	for _, id := range dockerNameCandidates(name, self) {
		var insp struct {
			ID     string        `json:"Id"`
			Image  string        `json:"Image"`
			Mounts []dockerMount `json:"Mounts"`
			Config struct {
				Env    []string          `json:"Env"`
				Labels map[string]string `json:"Labels"`
			} `json:"Config"`
		}
		if code, err := dockerAPI("GET", "/containers/"+id+"/json", nil, &insp); err != nil || code != 200 {
			continue
		}
		if seen[insp.ID] || insp.Config.Labels[signpostLabel] == "1" {
			continue
		}
		seen[insp.ID] = true
		env, l := dockerLeaveOutImagePaths(insp.Config.Env, insp.Image, insp.Mounts)
		out = append(out, env...)
		left = append(left, l...)
	}
	noteLeftOut(name, uniqueSorted(left))
	return out
}

// dockerLeaveOutImagePaths applies leaveOutImagePaths to a container's
// Config.Env, which the daemon has merged over its image's ENV: a key whose
// value is still the image's is the image's (Compose keeps no record of what
// it set; one it set to the image's own value is the image's here too, a path
// of the image either way). The paths handed over are its mounts: the secrets
// and the volumes its share serves.
func dockerLeaveOutImagePaths(env []string, image string, mounts []dockerMount) ([]string, []string) {
	var img struct {
		Config struct {
			Env []string `json:"Env"`
		} `json:"Config"`
	}
	if image == "" {
		return env, nil
	}
	if code, err := dockerAPI("GET", "/images/"+image+"/json", nil, &img); err != nil || code != 200 {
		return env, nil
	}
	paths := []string{secretsMount}
	for _, m := range mounts {
		paths = append(paths, m.Destination)
	}
	return leaveOutImagePaths(env, imageOnlyByValue(envMapOf(img.Config.Env), nil), paths)
}

// uniqueSorted is the distinct strings of s, sorted.
func uniqueSorted(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

// dockerNameCandidates lists the container ids a name resolves to, best first:
// the ones the receipt on the signpost records (a PARKED, stopped container),
// then the RUNNING containers the name owns on a network the agent shares.
// env-of needs this - a takeover parks a container and reads
// it stopped, while --env-of names a workload nobody parked and must find it
// RUNNING, which the receipt-only lookup missed (the mounted file came back
// empty for -c --env-of on Compose while -s got it).
//
// The bare name is NOT a candidate any more. It used to be appended as a
// container id or name, which the daemon resolves across every container it
// runs, so env-of and mount-volume reached workloads on networks the
// agent is not on, and their binds with them. What the name resolves to for
// the agent's networks is what nameOwners lists, and nothing else; the agent's
// own container is left out as well, since it is never the workload asked for.
func dockerNameCandidates(name string, self selfInfo) []string {
	var ids []string
	var sp struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if code, err := dockerAPI("GET", "/containers/"+signpostName(name)+"/json", nil, &sp); err == nil && code == 200 {
		for _, id := range strings.Split(sp.Config.Labels[parkedContainersLabel], ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
	}
	// A daemon that cannot list its containers leaves only the receipt: these
	// verbs read, so finding less is said by the verb that finds nothing.
	owners, _ := nameOwners(name, self.attachableNets())
	for _, o := range owners {
		if ownerIsAgent(o, self) {
			continue
		}
		ids = append(ids, o.id)
	}
	return ids
}

// k8sEnvOf reads the environment of the pods behind the parked Service: the
// Service's original selector is in the parking receipt, the pods are still
// running (a takeover repoints the Service, it does not scale the Deployment),
// and `exec cat /proc/1/environ` in the first of them returns what the process
// actually has - Secrets included, resolved by the pod, with no right to read
// Secrets asked for. That is mirrord's mechanism.
//
// Without pods/exec the spec is the fallback: the same variables, except that
// a valueFrom (a Secret or ConfigMap reference) has no value in it. Those are
// named on stderr so the session says which ones came through empty and what
// right would fill them.
func k8sEnvOf(ns, name string) []string {
	sel, code, err := k8sWorkloadSelector(ns, name)
	if err != nil {
		envNote("note: %s: the Service could not be read (code %d, %v), so no environment was projected", name, code, err)
		return nil
	}
	if len(sel) == 0 {
		envNote("note: %s: the Service has no selector and no parking receipt names one, so no pod to read", name)
		return nil
	}
	pods, code, err := k8sPodsSelected(ns, sel)
	if err != nil {
		if code != 403 {
			envNote("note: %s: listing pods for selector %s failed (code %d, %v)", name, labelSelector(sel), code, err)
		}
		if code == 403 {
			envNote("note: the agent may not list pods in %s, so %s starts with your environment alone. "+
				"Grant it: kubectl -n %s patch role plug-serve-names --type=json -p '[{\"op\":\"add\",\"path\":\"/rules/-\",\"value\":{\"apiGroups\":[\"\"],\"resources\":[\"pods\"],\"verbs\":[\"get\",\"list\"]}}]'", ns, name, ns)
		}
		return nil
	}
	var wpod *k8sWorkloadPod
	for i := range pods {
		if pods[i].Status.Phase == "Running" && len(pods[i].Spec.Containers) > 0 {
			wpod = &pods[i]
			break
		}
	}
	if wpod == nil {
		envNote("note: %s: no Running pod behind selector %s (%d pod(s) seen), so no environment to read", name, labelSelector(sel), len(pods))
		return nil
	}
	pod, container := wpod.Metadata.Name, wpod.Spec.Containers[0].Name
	if env, code, err := k8sExecEnviron(ns, pod, container); err == nil {
		raw, _ := k8sRawPod(ns, pod)
		return k8sLeaveOutImagePaths(ns, name, wpod, raw, nil, env)
	} else if code == 403 {
		envNote("note: the agent may not exec into pods in %s, so %s gets its variables from the pod SPEC: "+
			"values that come from a Secret or ConfigMap arrive empty. Grant it: kubectl -n %s patch role plug-serve-names "+
			"--type=json -p '[{\"op\":\"add\",\"path\":\"/rules/-\",\"value\":{\"apiGroups\":[\"\"],\"resources\":[\"pods/exec\"],\"verbs\":[\"get\",\"create\"]}}]'", ns, name, ns)
	} else if execNotFound(err) {
		// A distroless image: no `cat` to run. The kubelet resolves the same
		// spec into a clone of the workload, its own image, which the agent
		// reads with its own binary (workloadreader.go): Secrets,
		// ConfigMaps, envFrom and the image's ENV, all.
		r, rerr := k8sWorkloadReader(ns, name, wpod, 0)
		if rerr == nil {
			raw, perr := k8sRawPod(ns, pod)
			if perr == nil {
				env, xerr := k8sReadEnvThrough(ns, r, raw, container)
				if xerr == nil {
					envNote("note: %s's image has no `cat` (distroless): its variables were resolved by Kubernetes into the plug pod %s, "+
						"a clone of it (the same image, the same spec), and read there", name, r.pod)
					return k8sLeaveOutImagePaths(ns, name, wpod, raw, &r, env)
				}
				rerr = xerr
			} else {
				rerr = perr
			}
		}
		envNote("note: %s's image has no `cat` (distroless), and reading it through a plug pod failed: %v. %s gets its variables from the pod SPEC", name, rerr, name)
	} else {
		envNote("note: reading %s's environment from pod %s failed (%v); using the pod spec instead", name, pod, err)
	}
	return k8sSpecFallback(ns, name, pod, container)
}

// k8sLeaveOutImagePaths applies leaveOutImagePaths to what was read of the
// workload's first container. Which variables are the image's alone is read in
// a plug pod (k8sImageEnv): r when the environment was read through one, else
// the one a session's share keeps running. Without one the spec says it: a key
// it does not declare is the image's, unless an envFrom may have brought it,
// whose keys are a Secret's or a ConfigMap's to know (k8sImageOnly).
func k8sLeaveOutImagePaths(ns, name string, wpod *k8sWorkloadPod, raw k8sPodObject, r *workloadReader, env []string) []string {
	c := podContainer(raw, wpod.Spec.Containers[0].Name)
	if c == nil {
		return env
	}
	if r == nil {
		if found, ok := k8sFindClone(ns, name, asString(c["name"])); ok {
			r = &found
		}
	}
	var image map[string]string
	known := false
	if r != nil {
		image, known = k8sImageEnv(ns, *r)
	}
	kept, left := leaveOutImagePaths(env, k8sImageOnly(c, image, known), k8sHandedOver(wpod))
	noteLeftOut(name, left)
	return kept
}

// k8sImageOnly is the image-only rule for the container c: by value when the
// image's ENV is known, else by the spec's names. An envFrom without a prefix
// may have brought any key, so nothing is the image's alone then; one with a
// prefix may have brought the keys that start with it.
func k8sImageOnly(c map[string]any, image map[string]string, known bool) func(k, v string) bool {
	spec := map[string]bool{}
	for _, e := range asSlice(c["env"]) {
		spec[asString(asMap(e)["name"])] = true
	}
	if known {
		return imageOnlyByValue(image, spec)
	}
	var prefixes []string
	for _, f := range asSlice(c["envFrom"]) {
		p := asString(asMap(f)["prefix"])
		if p == "" {
			return func(string, string) bool { return false }
		}
		prefixes = append(prefixes, p)
	}
	return func(k, _ string) bool {
		if spec[k] {
			return false
		}
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				return false
			}
		}
		return true
	}
}

// k8sHandedOver is every path of the pod plug hands over: the first
// container's file mounts (what the share serves) and the
// claims any container mounts (the data volumes).
func k8sHandedOver(p *k8sWorkloadPod) []string {
	out := projectableMounts(p.Spec.Volumes, p.Spec.Containers[0].VolumeMounts)
	claim := map[string]bool{}
	for _, v := range p.Spec.Volumes {
		if v.PVC != nil && v.PVC.ClaimName != "" {
			claim[v.Name] = true
		}
	}
	for _, c := range p.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if claim[m.Name] {
				out = append(out, m.MountPath)
			}
		}
	}
	return out
}

// k8sSpecFallback is what the pod spec alone gives: every literal value with
// its $(VAR) expanded, every fieldRef and resourceFieldRef read off the pod,
// and, named so the session says it, what only a Secret or a ConfigMap holds:
// a key reference handed over empty, an envFrom source not applied at all.
func k8sSpecFallback(ns, name, pod, container string) []string {
	raw, err := k8sRawPod(ns, pod)
	if err != nil {
		envNote("note: %s: pod %s could not be read (%v), so no environment was projected", name, pod, err)
		return nil
	}
	r := specEnv(raw, podContainer(raw, container))
	if len(r.unresolved) > 0 {
		envNote("note: %s: empty because they come from a Secret or ConfigMap: %s", name, strings.Join(r.unresolved, ", "))
	}
	if len(r.skippedFrom) > 0 {
		envNote("note: %s: not applied, every variable they hold is missing: envFrom %s", name, strings.Join(r.skippedFrom, ", envFrom "))
	}
	return r.vars
}

func labelSelector(sel map[string]string) string {
	parts := make([]string, 0, len(sel))
	for k, v := range sel {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ",")
}

// k8sExecEnviron runs `cat /proc/1/environ` in the container over the exec
// subresource, which is a session rather than a request: the API server opens
// a connection to the kubelet and relays the process's streams over it,
// multiplexed by channel. WebSocket carries that since Kubernetes 1.31 (SPDY,
// a pre-HTTP/2 protocol nobody else kept, before that); one byte of channel id
// leads each frame, and channel 1 is stdout. stdout only, no stdin, no tty:
// the smallest shape of the protocol.
//
// The handshake is written by hand, without a WebSocket library, so the
// dependency tree stays what it was; and the method is GET, because that is
// what an upgrade is. An RBAC detail cost a withdrawn tag here: the API server
// evaluates a GET on /exec as the verb `get` and a POST as `create`, kubectl's
// SPDY path is a POST, and the manifest had granted `create` alone. GET got
// 403 with the rule in place, POST got 405 (no SPDY here), the agent fell back
// to the pod spec, and a service whose password comes from a Secret started
// with none. Kubernetes' own `edit` role grants both verbs on pods/exec; so
// does the manifest now, and this stays a GET.
func k8sExecEnviron(ns, pod, container string) ([]string, int, error) {
	out, code, err := k8sExec(ns, pod, container, "cat", "/proc/1/environ")
	if err != nil {
		return nil, code, err
	}
	return procEnviron(out), 0, nil
}

// k8sExec runs argv in the container and returns its stdout, which must not
// be empty: an empty environment or process status is not a thing a running
// container has, so a command that wrote nothing is said, not swallowed.
func k8sExec(ns, pod, container string, argv ...string) ([]byte, int, error) {
	out, code, err := k8sExecOutput(ns, pod, container, argv...)
	if err == nil && len(out) == 0 {
		return nil, 0, errors.New("exec opened but stdout carried nothing")
	}
	return out, code, err
}

// k8sExecOutput runs argv in the container over the exec subresource and
// returns its stdout bytes (binary-safe), empty when the command wrote nothing,
// as an empty file read with cat does. One place, because reading a process's
// environment and reading its mounted files are the same handshake with a
// different command. A command that FAILED is an error whatever it wrote.
func k8sExecOutput(ns, pod, container string, argv ...string) ([]byte, int, error) {
	token, err := os.ReadFile(k8sSA + "/token")
	if err != nil {
		return nil, 0, err
	}
	q := url.Values{}
	q.Set("container", container)
	q.Set("stdout", "true")
	q.Set("stderr", "true")
	for _, a := range argv {
		q.Add("command", a)
	}
	addr, host := k8sAPIHost()
	path := "/api/v1/namespaces/" + ns + "/pods/" + pod + "/exec?" + q.Encode()

	conn, err := k8sExecDial(addr, host)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	key := make([]byte, 16)
	_, _ = rand.Read(key)
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Authorization: Bearer " + strings.TrimSpace(string(token)) + "\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\n" +
		"Sec-WebSocket-Protocol: v4.channel.k8s.io\r\n" +
		"\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return nil, 0, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		return nil, resp.StatusCode, fmt.Errorf("exec handshake: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	stdout, err := readChannelFrames(br, 1)
	var failed execFailure
	if errors.As(err, &failed) {
		// The command's own failure: what it wrote is not its answer. A tar
		// that cannot stat a single path still writes a valid, empty archive,
		// and taking those bytes for the files was a session told its secrets
		// were materialised over an empty directory.
		return nil, 0, err
	}
	if err != nil && len(stdout) == 0 {
		return nil, 0, err
	}
	return stdout, 0, nil
}

// k8sExecDial opens the exec handshake's connection: TLS to the API server,
// trusting what the REST client trusts (k8sTLSConfig). A var so a test can hand
// the handshake a plain connection to a fake server; nothing in the agent
// reassigns it.
var k8sExecDial = func(addr, serverName string) (net.Conn, error) {
	cfg := k8sTLSConfig().Clone()
	cfg.ServerName = serverName
	d := &net.Dialer{Timeout: 10 * time.Second}
	return tls.DialWithDialer(d, "tcp", addr, cfg)
}

// readChannelFrames reads WebSocket frames from a server (never masked) until
// the connection closes or a close frame arrives, and concatenates the payload
// of every binary/text frame whose first byte is the wanted channel. Pure over
// its reader, so the framing is proven on bytes rather than on a cluster.
//
// Channel 3 is the API server's own verdict on the exec, a JSON Status: it is
// where "executable file not found" lives when the target image has no `cat`,
// which hashicorp/http-echo, a distroless image, does not. An evening was
// spent on an exec that opened and carried nothing, because this channel was
// dropped on the floor. It is returned as the error now, so the note names it.
//
// Channel 2, the command's stderr, is kept for that error only: it is where
// the line that says WHY lives ("cat: /etc/tls/ca.crt: Permission denied").
func readChannelFrames(r *bufio.Reader, channel byte) ([]byte, error) {
	var out, stderr, status []byte
	// A stream that ends without its close frame, after the verdict came, is
	// still that verdict.
	ended := func(err error) ([]byte, error) {
		if len(status) > 0 {
			return out, execStatusError(status, stderr)
		}
		return out, err
	}
	for {
		h0, err := r.ReadByte()
		if err != nil {
			return ended(err)
		}
		h1, err := r.ReadByte()
		if err != nil {
			return ended(err)
		}
		opcode := h0 & 0x0f
		masked := h1&0x80 != 0
		n := uint64(h1 & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return ended(err)
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return ended(err)
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(r, mask[:]); err != nil {
				return ended(err)
			}
		}
		if n > 16<<20 {
			return out, fmt.Errorf("exec: frame of %d bytes", n)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return ended(err)
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8: // close
			return out, execStatusError(status, stderr)
		case 0x1, 0x2: // text, binary
			if len(payload) == 0 {
				continue
			}
			switch payload[0] {
			case channel:
				out = append(out, payload[1:]...)
			case 2:
				if len(stderr) < 4096 {
					stderr = append(stderr, payload[1:]...)
				}
			case 3:
				status = append(status, payload[1:]...)
			}
		}
	}
}

// execFailure is the command's own failure, as the API server reports it on
// channel 3 (a non-zero exit, no such executable), told apart from a stream
// that broke: what a failed command wrote is not an answer.
type execFailure struct{ msg string }

func (e execFailure) Error() string { return e.msg }

// execStatusError turns the channel-3 Status into an execFailure when it says
// Failure, and nil when it says Success or said nothing. The command's own
// stderr names the cause better than the Status ("command terminated with
// non-zero exit code"), so it is the message when there is one.
func execStatusError(status, stderr []byte) error {
	if len(status) == 0 {
		return nil
	}
	var st struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if json.Unmarshal(status, &st) != nil {
		return fmt.Errorf("exec ended with an unreadable status: %.200s", string(status))
	}
	if st.Status == "Success" {
		return nil
	}
	if why := stderrLines(stderr); why != "" {
		return execFailure{why}
	}
	return execFailure{"exec: " + strings.TrimSpace(st.Message+" "+st.Reason)}
}

// stderrLines is a command's stderr on one line, for a message: its non-blank
// lines joined, cut at 300 bytes.
func stderrLines(stderr []byte) string {
	var lines []string
	for _, l := range strings.Split(string(stderr), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	s := strings.Join(lines, "; ")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
