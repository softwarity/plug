package main

// plug doctor — read-only health checks for everything plug touches: the
// binaries (launcher, cached cores, the privileged service/daemon and ITS
// version — the one thing the per-cluster version mechanism does not refresh),
// the system state (a resolver still pointed at plug with no session alive),
// and each profile's cluster (agent reachable, version, dynamic-`-s` backend,
// NXDOMAIN-era agent or not). Every finding carries its remedy. When problems
// are found on an interactive terminal, doctor offers to open a pre-filled
// GitHub issue — the browser is the auth AND the review step (the repo is
// public: hostnames/IPs are redacted from the report first).

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/softwarity/plug/cli/internal/tun"
	"github.com/softwarity/plug/cli/internal/tunnel"
)

type checkStatus int

const (
	stOK checkStatus = iota
	stWarn
	stFail
	stSkip
)

type check struct {
	area   string // "local" | profile name
	name   string
	status checkStatus
	detail string // shown after the name; may contain hostnames (redacted in the issue)
	remedy string // one line, only for warn/fail
}

func (s checkStatus) glyph() string {
	switch s {
	case stOK:
		return "✓"
	case stWarn:
		return "!"
	case stFail:
		return "✗"
	default:
		return "·"
	}
}

func cmdDoctor(args []string) {
	only := ""
	fix := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-p", "--profile":
			if i+1 >= len(args) {
				fatal("missing value for %s", args[i])
			}
			i++
			only = args[i]
		case "--fix":
			fix = true
		default:
			fatal("usage: plug doctor [-p profile] [--fix]")
		}
	}
	doctorFix = fix

	var checks []check
	add := func(c check) { checks = append(checks, c) }

	doctorLocal(add)

	profiles := listProfiles()
	if only != "" {
		profiles = []string{only}
	}
	for _, p := range profiles {
		doctorProfile(p, add)
	}
	if len(profiles) == 0 {
		add(check{area: "local", name: "profiles", status: stWarn,
			detail: "none configured", remedy: "plug -p <name> to create one (or install from a cluster)"})
	}

	// ---- render ----
	fails, warns := 0, 0
	area := ""
	for _, c := range checks {
		if c.area != area {
			area = c.area
			title := area
			if area != "local" {
				title = "profile " + area
			}
			fmt.Printf("\n%s\n", title)
		}
		fmt.Printf("  %s %-28s %s\n", c.status.glyph(), c.name, c.detail)
		if c.remedy != "" && c.status != stOK && c.status != stSkip {
			fmt.Printf("      → %s\n", c.remedy)
		}
		switch c.status {
		case stFail:
			fails++
		case stWarn:
			warns++
		}
	}
	fmt.Println()
	switch {
	case fails > 0:
		fmt.Printf("%d problem(s), %d warning(s).\n", fails, warns)
	case warns > 0:
		fmt.Printf("no problems, %d warning(s).\n", warns)
	default:
		fmt.Println("all good.")
	}

	if fails+warns > 0 {
		offerIssue(checks)
	}
	if fails > 0 {
		os.Exit(1)
	}
}

// doctorFix — --fix applies the SAFE repairs while checking: purge a truncated
// cached core (it re-downloads on next use), restore a resolver left stale by a
// datapath that died, and stop a datapath that is alive but no longer answering.
//
// That last one touches the user's sessions, which the others deliberately do
// not — the exception holds because in THAT state the sessions are already
// broken: their resolver is mute, cluster names do not resolve, and nothing will
// free them (the reaper counts sessions, not health). Preserving them preserves
// nothing. The diagnosis is confirmed twice before acting, so a probe that times
// out on a loaded machine cannot cost a healthy daemon.
//
// Anything touching privileges or the cluster stays a printed remedy on purpose.
var doctorFix bool

// datapathVerdict is the ONE place `plug down` is the right answer: a daemon
// that is alive but whose netstack has stopped answering. Nothing else reaches
// it — the reaper only counts clients, so it will keep this corpse running for
// as long as one session is registered, and closing the sessions frees it only
// after the fact.
//
// Split out from the probing so the decision is testable, and so the rule stays
// visible: alive AND responsive is the normal state and says nothing; alive and
// mute is the only state that warrants stopping it by hand.
func datapathVerdict(alive, responsive, stopped bool) (check, bool) {
	const name = "datapath"
	switch {
	case !alive:
		return check{}, false // no daemon: other checks own that story
	case responsive:
		return check{area: "local", name: name, status: stOK,
			detail: "the running datapath answers its own resolver"}, true
	case stopped:
		return check{area: "local", name: name, status: stOK,
			detail: "the daemon was alive but no longer answering — stopped it; relaunch your sessions"}, true
	default:
		return check{area: "local", name: name, status: stFail,
			detail: "the daemon is alive but its resolver stopped answering — cluster names cannot resolve, " +
				"and it will not stop on its own (the reaper only counts sessions)",
			remedy: "plug doctor --fix (stops it), then relaunch your sessions"}, true
	}
}

// doctorLocal collects the machine-side checks: binaries, cache, privilege,
// the service/daemon, the system resolver state, Docker Desktop.
func doctorLocal(add func(check)) {
	// Launcher.
	self, _ := os.Executable()
	add(check{area: "local", name: "launcher", status: stOK,
		detail: fmt.Sprintf("v%s (%s)", shortVersion(version), self)})

	// Cached cores: a truncated download must never be trusted (ensureVersion
	// refuses them, but say it here too).
	if entries, err := os.ReadDir(versionsDir()); err == nil {
		var vers, broken []string
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := "plug"
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			if fi, err := os.Stat(filepath.Join(versionsDir(), e.Name(), name)); err == nil && fi.Size() > minBinarySize {
				vers = append(vers, e.Name())
			} else {
				broken = append(broken, e.Name())
			}
		}
		st, detail, remedy := stOK, strings.Join(vers, ", "), ""
		if detail == "" {
			detail = "none yet"
		}
		if len(broken) > 0 {
			if doctorFix {
				for _, v := range broken {
					_ = os.RemoveAll(filepath.Join(versionsDir(), v))
				}
				detail += " — purged truncated: " + strings.Join(broken, ", ") + " (re-downloads on next use)"
			} else {
				st = stWarn
				detail += " — broken: " + strings.Join(broken, ", ")
				remedy = "rm -r " + versionsDir() + "/<broken> (it will re-download; or: plug doctor --fix)"
			}
		}
		add(check{area: "local", name: "cached cores", status: st, detail: detail, remedy: remedy})
	}

	// Leftovers where the store used to live. prune clears them; doctor's job is
	// to say they are there, since nothing else will — the current store is
	// somewhere else and a `cached cores` line about it would look like the whole
	// truth.
	if old := legacyVersionsDir(); old != "" {
		if entries, err := os.ReadDir(old); err == nil && len(entries) > 0 {
			add(check{area: "local", name: "old core cache", status: stWarn,
				detail: fmt.Sprintf("%d core(s) left in %s, where the store used to be", len(entries), old),
				remedy: "plug prune (it clears that directory; nothing runs from there any more)"})
		}
	}

	// Per-OS: privilege grant, service/daemon state + version, resolver state.
	doctorOS(add)

	// Can the machine resolve AT ALL, through the path applications use?
	doctorResolution(add)

	// Sessions currently registered (the graft/registry view).
	doctorSessions(add)
	// Sessions serving a name that no profile accounts for; the others are
	// listed, and probed, under their profile.
	doctorServedElsewhere(add)

	// Live mounts left behind by a session that died (mount.go).
	doctorMounts(add)
}

// resolveProbeHost is a name plug itself needs — the registry it asks about
// updates — rather than an arbitrary third party picked to have something to
// look up.
const resolveProbeHost = "registry-1.docker.io"

// resolveStall: a working resolver answers a dotted name in milliseconds. This
// is not a performance opinion, it is the line past which something is timing
// out and retrying rather than answering.
const resolveStall = 2 * time.Second

// doctorResolution asks the one question every other check here skips: can this
// machine resolve a name THROUGH THE PATH APPLICATIONS USE?
//
// Everything else probes plug's own stub, and the stub is rarely the thing that
// breaks. It cost an afternoon: the stub answered in 15ms, `getaddrinfo`
// failed after 30 seconds, nothing on the machine could resolve anything — and
// doctor printed "no problems", then pointed at Docker Desktop because its one
// canned remedy for slowness lives there.
//
// So: one dotted name, resolved the way a program resolves it. If that fails
// while the datapath is healthy, the OS resolver is not delivering the stub's
// answers, and no amount of Docker configuration will change it.
func doctorResolution(add func(check)) {
	start := time.Now()
	_, err := net.LookupHost(resolveProbeHost)
	took := time.Since(start)

	add(resolutionVerdict(err, took))
}

// resolutionVerdict turns ONE measurement into a check — split from the probe
// so the reasoning is testable without a network, the same way nxdomainVerdict
// is. That split is not a formality here: the verdict is what was wrong, not
// the measurement.
func resolutionVerdict(err error, took time.Duration) check {
	const name = "name resolution"
	switch {
	case err != nil:
		return check{area: "local", name: name, status: stWarn,
			detail: fmt.Sprintf("%s did not resolve (%s) — through getaddrinfo, the path your programs use. "+
				"plug's own resolver may well be answering; this says the system one is not passing it on",
				resolveProbeHost, took.Round(100*time.Millisecond)),
			remedy: resolverRestartRemedy()}
	case took >= resolveStall:
		return check{area: "local", name: name, status: stWarn,
			detail: fmt.Sprintf("%s resolved, but took %s — something on the system resolver path is retrying rather than answering",
				resolveProbeHost, took.Round(100*time.Millisecond)),
			remedy: resolverRestartRemedy()}
	default:
		return check{area: "local", name: name, status: stOK,
			detail: fmt.Sprintf("dotted names resolve through getaddrinfo (%s in %s)", resolveProbeHost, took.Round(time.Millisecond))}
	}
}

// doctorProfile checks one cluster: reachability + agent version over the get
// user, then — through the real tunnel — the agent's own `info` (which dynamic
// -s backend this deployment has) and the `resolve` probe (a pre-2.2 agent has
// neither, which also means no honest-NXDOMAIN and no -c support).
func doctorProfile(name string, add func(check)) {
	pcfg, err := readProfileSoft(name)
	if err != nil {
		add(check{area: name, name: "profile", status: stFail,
			detail: err.Error(), remedy: "plug rm " + name + " (or fix ~/.plug/" + name + ".conf)"})
		return
	}
	host, port := pcfg.host, pcfg.port
	cfg := pcfg
	// The live sessions serving a name on this cluster come last, probed through
	// the tunnel opened below when there is one, and listed without it when
	// there is not: whichever return ends the checks, this runs, and only then
	// is the tunnel closed.
	var probe *tunnel.Transport
	defer func() {
		if probe != nil {
			doctorServed(name, net.JoinHostPort(host, port), probe, add)
			probe.Close()
			return
		}
		doctorServed(name, net.JoinHostPort(host, port), nil, add)
	}()
	ver, err := agentVersion(cfg)
	if err != nil {
		add(check{area: name, name: "agent", status: stFail,
			detail: fmt.Sprintf("unreachable at %s:%s", host, port),
			remedy: "is the cluster up? plug test " + name})
		return
	}
	add(check{area: name, name: "agent", status: stOK,
		detail: fmt.Sprintf("v%s at %s:%s", shortVersion(ver), host, port)})

	// A key that cannot be offered is a finding, not an exit: the MCP server
	// runs this for an editor and must answer, not die (see refusal.go).
	keys, err := cfg.authKeysErr()
	if err != nil {
		add(check{area: name, name: "profile key", status: stFail,
			detail: err.Error(), remedy: "plug keygen -p " + name + ", or remove the key line from the profile"})
		return
	}
	tr, err := tunnel.Dial(host, port, sshUser, keys, tun.SharedKnownHosts(), nil)
	if err != nil {
		add(check{area: name, name: "tunnel user", status: stFail,
			detail: err.Error(), remedy: "the agent image may be too old — redeploy softwarity/plug"})
		return
	}
	probe = tr

	if out, err := tr.Exec("info"); err == nil && strings.HasPrefix(out, "version=") {
		doctorInfo(name, out, add)
		add(check{area: name, name: "agent features", status: stOK,
			detail: "≥ 2.2 (honest NXDOMAIN, -c, takeover)"})
	} else {
		add(check{area: name, name: "agent features", status: stWarn,
			detail: "pre-2.2 agent (no NXDOMAIN check, no -c)",
			remedy: "redeploy the softwarity/plug image, sessions pick it up on restart"})
	}
}

// doctorInfo reads what the agent says of its deployment in `info`: the
// backend that serves -s names and, on Kubernetes, the RBAC report, one
// field per probe (k8sGrantProbes on the agent side). A field an older agent
// does not send is "too old to know", never a missing rule.
func doctorInfo(name, out string, add func(check)) {
	backend, grant, execGrant, sliceGrant, doubled := "none", "", "", "", ""
	mountGrant, standinGrant := "", ""
	for _, f := range strings.Fields(out) {
		if v, ok := strings.CutPrefix(f, "backend="); ok {
			backend = v
		}
		if v, ok := strings.CutPrefix(f, "endpoints="); ok {
			grant = v
		}
		if v, ok := strings.CutPrefix(f, "exec="); ok {
			execGrant = v
		}
		if v, ok := strings.CutPrefix(f, "endpointslices="); ok {
			sliceGrant = v
		}
		if v, ok := strings.CutPrefix(f, "mount="); ok {
			mountGrant = v
		}
		if v, ok := strings.CutPrefix(f, "standin="); ok {
			standinGrant = v
		}
		if v, ok := strings.CutPrefix(f, "doubled="); ok {
			doubled = v
		}
	}
	if backend == "none" {
		add(check{area: name, name: "-s names", status: stFail,
			detail: "the agent cannot create cluster names",
			remedy: "mount /var/run/docker.sock (on Swarm, on a manager node), or apply plug-k8s.yaml"})
	} else {
		add(check{area: name, name: "-s names", status: stOK, detail: backend})
	}
	// The one line to read first on Kubernetes: is the RBAC the agent was
	// deployed with as new as the agent? `plug update` moves the image and
	// never the manifest, so every grant a newer agent needs is missing until
	// someone re-applies it - and "no problems, 1 warning" is not what half
	// the traffic going to the wrong pod should read as. A FAIL, naming each
	// missing rule with the version that needs it, and the two ways to fix it.
	if backend == "kubernetes" {
		var missing []string
		if grant == "missing" {
			missing = append(missing, "endpoints (2.12.0: a served name points at the one agent pod holding the session)")
		}
		if execGrant == "missing" {
			missing = append(missing, "pods + pods/exec (2.16.0: the parked workload's environment and secrets)")
		}
		if sliceGrant == "missing" {
			missing = append(missing, "discovery.k8s.io/endpointslices (2.20.1: a taken-over name answers from your process ALONE, not half the time)")
		}
		if mountGrant == "missing" {
			missing = append(missing, "pods create/delete + persistentvolumeclaims (2.20.0: the live mount's helper pod beside the workload)")
		}
		if standinGrant == "missing" {
			missing = append(missing, "apps/statefulsets (3.0.0: your process takes the place of a StatefulSet's pods, which stop for the session)")
		}
		if len(missing) > 0 {
			add(check{area: name, name: "kubernetes RBAC", status: stFail,
				detail: fmt.Sprintf("the Role the agent runs with is OLDER than the agent (v%s): %d rule(s) missing - %s",
					shortVersion(agentVersionOf(out)), len(missing), strings.Join(missing, "; ")),
				remedy: "re-apply deploy/plug-k8s.yaml for this version, or update the chart that deploys the agent " +
					"(plug update moves the image, never the manifest); each rule alone is given below"})
		} else if grant == "granted" {
			add(check{area: name, name: "kubernetes RBAC", status: stOK, detail: "every rule this agent's version needs is granted"})
		}
	}
	// The RBAC a Kubernetes agent was DEPLOYED with, which `plug update` never
	// touches: it moves the image and never the manifest. Without the
	// endpoints grant a served name still works, by the old shape - the agent
	// adds `app: plug` to the Service's SELECTOR instead of writing Endpoints
	// - and that is a field a GitOps controller may also own. When the two
	// disagree the takeover's receipt can be dropped, and the Service is then
	// left selecting a pod that is gone: no endpoints, no traffic. Recent
	// agents repair that on their own at boot, which is a net and not a fix.
	if grant == "missing" {
		add(check{area: name, name: "endpoints grant", status: stWarn,
			detail: "this cluster's RBAC predates it: served names go through the Service selector",
			remedy: "re-apply deploy/plug-k8s.yaml, or grant it alone: kubectl -n <ns> patch role " +
				"plug-serve-names --type=json -p '[{\"op\":\"add\",\"path\":\"/rules/-\"," +
				"\"value\":{\"apiGroups\":[\"\"],\"resources\":[\"endpoints\"]," +
				"\"verbs\":[\"get\",\"create\",\"update\",\"delete\"]}}]'"})
	} else if grant == "granted" {
		add(check{area: name, name: "endpoints grant", status: stOK,
			detail: "served names carry their own Endpoints"})
	}
	// The environment a plugged process inherits from the workload it
	// replaces is read with `exec` in the parked pod. Without that right the
	// agent reads the pod SPEC instead, and every variable that comes from a
	// Secret or ConfigMap arrives empty - the service starts and cannot log
	// in anywhere, which looks like anything but a missing RBAC rule.
	if execGrant == "missing" {
		add(check{area: name, name: "exec grant", status: stWarn,
			detail: "the agent may not exec into pods: a plugged service gets its variables from the pod spec, " +
				"and those that come from a Secret or ConfigMap arrive empty",
			remedy: "re-apply deploy/plug-k8s.yaml, or grant it alone: kubectl -n <ns> patch role " +
				"plug-serve-names --type=json -p '[{\"op\":\"add\",\"path\":\"/rules/-\"," +
				"\"value\":{\"apiGroups\":[\"\"],\"resources\":[\"pods\"],\"verbs\":[\"get\",\"list\"]}}," +
				"{\"op\":\"add\",\"path\":\"/rules/-\",\"value\":{\"apiGroups\":[\"\"],\"resources\":[\"pods/exec\"]," +
				"\"verbs\":[\"get\",\"create\"]}}]'"})
	} else if execGrant == "granted" {
		add(check{area: name, name: "exec grant", status: stOK,
			detail: "a plugged service inherits the parked pod's environment, secrets included"})
	}
	// A TAKEN-OVER Service keeps the slice Kubernetes built for its pod
	// unless the agent may delete it: kube-proxy then routes over both,
	// and half the requests still reach the deployed workload - a bug that
	// looks like "my change is there one time in two". The agent removes
	// that slice at park, and repairs a parked name it finds doubled at
	// every sweep, when it has the right.
	if sliceGrant == "missing" {
		add(check{area: name, name: "endpointslices grant", status: stFail,
			detail: "the agent may not delete the EndpointSlice Kubernetes built for a taken-over Service's pod: " +
				"half of that name's requests still reach the deployed workload",
			remedy: "re-apply deploy/plug-k8s.yaml, or grant it alone: kubectl -n <ns> patch role " +
				"plug-serve-names --type=json -p '[{\"op\":\"add\",\"path\":\"/rules/-\"," +
				"\"value\":{\"apiGroups\":[\"discovery.k8s.io\"],\"resources\":[\"endpointslices\"]," +
				"\"verbs\":[\"list\",\"deletecollection\"]}}]'"})
	} else if sliceGrant == "granted" {
		add(check{area: name, name: "endpointslices grant", status: stOK,
			detail: "a taken-over name answers from your process alone"})
	}
	// The live mount starts a helper pod beside the workload, on the
	// workload's claim. A Role from before it lets every session start and
	// fails each mount, the automatic ones of -s included, at its first step.
	if mountGrant == "missing" {
		add(check{area: name, name: "mount grant", status: stWarn,
			detail: "the agent may not create the helper pod a live mount is: every --mount, and the volumes " +
				"-s mounts on its own, fails at session start",
			remedy: "re-apply deploy/plug-k8s.yaml, or grant it alone: kubectl -n <ns> patch role " +
				"plug-serve-names --type=json -p '[{\"op\":\"add\",\"path\":\"/rules/-\"," +
				"\"value\":{\"apiGroups\":[\"\"],\"resources\":[\"pods\"],\"verbs\":[\"create\",\"delete\"]}}," +
				"{\"op\":\"add\",\"path\":\"/rules/-\",\"value\":{\"apiGroups\":[\"\"],\"resources\":[\"persistentvolumeclaims\"]," +
				"\"verbs\":[\"get\"]}}]'"})
	} else if mountGrant == "granted" {
		add(check{area: name, name: "mount grant", status: stOK,
			detail: "a workload's volumes can be mounted on this machine"})
	}
	if doubled != "" {
		add(check{area: name, name: "taken-over names", status: stFail,
			detail: "still routed to the deployed pod for half their requests: " + doubled,
			remedy: "re-apply deploy/plug-k8s.yaml (the agent then repairs it within a minute), or by hand: " +
				"kubectl -n <ns> delete endpointslice -l kubernetes.io/service-name=<name>," +
				"endpointslice.kubernetes.io/managed-by=endpointslice-controller.k8s.io"})
	}
}

// readProfileSoft reads a profile without loadProfile's fatal — doctor reports
// a broken profile as a finding, it must not die on it. Same parser as
// loadProfile (parseProfile), so every key the launcher honours is reported
// here too; the port defaults because the callers (doctor, versions, prune,
// update, the MCP server) dial the agent with it and have no resolveConfig to
// fill it in. The name is checked before profilePath sees it, since that one is
// fatal on a bad name and a bad name is exactly what this must report instead.
func readProfileSoft(name string) (config, error) {
	if err := checkProfileName(name); err != nil {
		return config{}, err
	}
	data, err := readUserOwnedFile(profilePath(name)) // as loadProfile reads it
	if err != nil {
		return config{}, fmt.Errorf("unreadable: %v", err)
	}
	cfg, _, err := parseProfile(data)
	if err != nil {
		return config{}, err
	}
	if cfg.host == "" {
		return config{}, fmt.Errorf("no host in the profile")
	}
	if cfg.port == "" {
		cfg.port = defaultPort
	}
	cfg.profile = name
	return cfg, nil
}

// ---- the GitHub issue offer ----

// offerIssue proposes opening a pre-filled issue when doctor found something
// and stdin is a terminal. The BROWSER is both the auth and the review step:
// the user sees (and can edit) exactly what would be posted — important, since
// the repo is public and the report describes their infrastructure. Hostnames
// and IPs are redacted from the body beforehand.
func offerIssue(checks []check) {
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return // not interactive — never block a script
	}
	fmt.Print("report this to github.com/softwarity/plug as an issue? [y/N] ")
	var ans string
	fmt.Scanln(&ans)
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		return
	}
	u := issueURL(checks)
	fmt.Println("opening (review and edit before submitting):")
	fmt.Println("  " + u)
	openBrowser(u)
}

// issueURL builds the pre-filled new-issue URL: a summary, not a dump — only
// the warn/fail lines, hostnames/IPs redacted, plus the environment header.
func issueURL(checks []check) string {
	var b strings.Builder
	fmt.Fprintf(&b, "`plug doctor` report — plug v%s, %s/%s\n\n", version, runtime.GOOS, runtime.GOARCH)
	b.WriteString("```\n")
	seq := map[string]int{}
	for _, c := range checks {
		if c.status != stWarn && c.status != stFail {
			continue
		}
		area := c.area
		if area != "local" {
			if _, ok := seq[area]; !ok {
				seq[area] = len(seq) + 1
			}
			area = fmt.Sprintf("cluster-%d", seq[area])
		}
		fmt.Fprintf(&b, "%s [%s] %s: %s\n", c.status.glyph(), area, c.name, redact(c.detail))
		if c.remedy != "" {
			fmt.Fprintf(&b, "    → %s\n", redact(c.remedy))
		}
	}
	b.WriteString("```\n\n(what were you doing / anything to add?)\n")
	return "https://github.com/softwarity/plug/issues/new?title=" +
		url.QueryEscape("doctor: ") + "&body=" + url.QueryEscape(b.String())
}

// redact masks IPs and likely hostnames (dotted names that are not paths) so
// an internal topology never lands in a public issue by reflex. Ports survive:
// "10.2.3.4:2222" → "x.x.x.x:2222", "neo.corp:2222" → "redacted.host:2222".
func redact(s string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		host := f
		if h, p, ok := strings.Cut(f, ":"); ok && !strings.Contains(p, "/") {
			host = h
		}
		trimmed := strings.Trim(host, "(),")
		if trimmed == "" || strings.ContainsAny(trimmed, "/~") {
			continue // a path, never a hostname
		}
		switch {
		case net.ParseIP(trimmed) != nil:
			fields[i] = strings.Replace(f, trimmed, "x.x.x.x", 1)
		case strings.Contains(trimmed, ".") && !looksLikeVersion(trimmed):
			fields[i] = strings.Replace(f, trimmed, "redacted.host", 1)
		}
	}
	return strings.Join(fields, " ")
}

// fileExists is the tiny stat wrapper the per-OS checks share.
func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// looksLikeVersion tells "v2.1.0"/"2.1.0" apart from a hostname — versions are
// dots and digits only (an optional leading v), and must stay readable in the
// issue body.
func looksLikeVersion(s string) bool {
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && r != '.' {
			return false
		}
	}
	return true
}

func openBrowser(u string) {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", u)
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		c = exec.Command("xdg-open", u)
	}
	if err := c.Start(); err != nil {
		fmt.Println("(could not open a browser — copy the URL above)")
	}
}

// doctorDNSForwarding reports where plug sends the names it does not own.
//
// It was written out three times, once per OS file, and nothing about it is
// per-OS: tun.CurrentUpstreams carries no build tag. The three had already begun
// to differ in the way copies differ, the darwin one carrying a paragraph
// explaining why a public resolver is a warning and not a failure while the
// other two carried the same code with no explanation.
//
// A public resolver here is worth saying out loud. It keeps ordinary names
// working, which is why it looks fine, and it is exactly why the internal ones
// stop resolving: those lookups leave the network to ask a server that has never
// heard of them.
func doctorDNSForwarding(add func(check)) {
	if ups := tun.CurrentUpstreams(); len(ups) > 0 {
		var plain, scoped []string
		for _, u := range ups {
			if dom, srv, ok := strings.Cut(u, "="); ok {
				scoped = append(scoped, "*."+dom+" -> "+srv)
			} else {
				plain = append(plain, u)
			}
		}
		d := "forwarding dotted names to " + strings.Join(plain, ", ")
		if len(scoped) > 0 {
			d += "; " + strings.Join(scoped, "; ") + " (domain-scoped, as the system had it)"
		}
		st := stOK
		for _, u := range plain {
			// Any well-known public resolver, not the two that used to be spelled
			// out here: somebody who sets one by hand is as likely to type Quad9
			// or OpenDNS, and the consequence is identical.
			if n := publicResolverName(u); n != "" {
				st = stWarn
				d += " - " + n + " is a PUBLIC resolver: internal names will not resolve, and these lookups leave your network"
				break
			}
		}
		add(check{area: "local", name: "dns forwarding", status: st, detail: d})
	}
	doctorCaptivePortal(add)
}

// doctorCaptivePortal explains the one failure people blame plug for and plug
// did not cause: hand-set public resolvers on a network that holds DNS until you
// sign in.
//
// Reported WITH OR WITHOUT a session, deliberately. The moment somebody is stuck
// in front of a portal is the moment no session is running, so a check that
// needed one would be silent exactly when it is wanted.
//
// The probes are last and conditional: they cost two timeouts, and they only run
// once everything free has already matched.
func doctorCaptivePortal(add func(check)) {
	f := captiveCollect()
	name := captiveCandidate(f)
	if name == "" {
		return
	}
	answers := false
	for _, r := range f.configured {
		if resolverAnswers(r, 1500*time.Millisecond) {
			answers = true
			break
		}
	}
	if captiveVerdict(f, answers, gatewayAnswers(f.gateway, 1500*time.Millisecond)) == "" {
		return
	}
	add(check{area: "local", name: "captive portal", status: stWarn,
		detail: "this network answers DNS only from " + strings.Join(f.dhcp, ", ") +
			", and this machine asks " + name + " (" + strings.Join(f.configured, ", ") +
			") - which it will not route until you sign in, so the portal page never loads. " +
			"plug does not set these servers; it hands them back untouched at teardown",
		remedy: captiveRemedy(f)})
}

// agentVersionOf reads the version= field of an `info` line.
func agentVersionOf(info string) string {
	for _, f := range strings.Fields(info) {
		if v, ok := strings.CutPrefix(f, "version="); ok {
			return v
		}
	}
	return "?"
}
