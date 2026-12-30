package agent

import (
	"sort"
	"strings"
)

// The environment of the workload a session replaces, handed to the process
// that replaces it. A -s that takes a deployed service's place gives that
// process the service's variables by default: "your process behaves as it
// would inside the cluster" is the whole promise, and the configuration is
// part of it. Until now the credentials a developer needed ended up in
// package.json, in the clear, retyped from the deployment.
//
// Read from the RUNNING process where the platform allows it (docker inspect
// hands Config.Env already resolved; on Swarm a task's inspect, or the service
// spec over its image's ENV when no task runs on the agent's node; on
// Kubernetes /proc/1/environ inside the parked pod), so what came from a
// Secret arrives as the pod already has it, with no extra right to read
// Secrets. The verb answers "KEY=VALUE" lines, one per variable, values as
// they are; the client does the merging.

// envExcluded is what a process must NOT inherit from a container: what
// describes the container's own runtime rather than the application, and
// what the client machine sets for itself. mirrord keeps the same kind of
// list. KUBERNETES_* and the *_SERVICE_HOST/PORT pairs kube injects are the
// ones that bite hardest: an address that only exists inside the cluster,
// handed to a process outside it.
func envExcluded(key string) bool {
	switch key {
	case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "PWD", "OLDPWD", "TMPDIR", "TMP", "TEMP",
		"HOSTNAME", "TERM", "LANG", "LC_ALL", "SHLVL", "_",
		"GOPATH", "GOROOT", "GOFLAGS", "PYTHONPATH", "PYTHONHOME", "JAVA_HOME", "JAVA_TOOL_OPTIONS",
		"NODE_OPTIONS", "BASH_ENV", "PERL5OPT", "RUBYOPT",
		"NODE_PATH", "RUBYLIB", "GEM_HOME", "GEM_PATH", "BUNDLE_PATH", "LD_LIBRARY_PATH", "LD_PRELOAD",
		"DYLD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES":
		return true
	}
	if strings.HasPrefix(key, "KUBERNETES_") || strings.HasPrefix(key, "PLUG_") {
		return true
	}
	// The service links kube injects for every Service in the namespace:
	// FOO_SERVICE_HOST, FOO_SERVICE_PORT, FOO_PORT=tcp://ip:port, and the
	// FOO_PORT_<n>_TCP{,_ADDR,_PORT,_PROTO} family. Read off a real pod: sixty
	// of them for a namespace of twenty services, every one a ClusterIP that
	// exists nowhere but inside the cluster. An application's own FOO_PORT=3000
	// is not a tcp:// URL, and that is the difference: only the kube shapes go.
	return strings.HasSuffix(key, "_SERVICE_HOST") || strings.HasSuffix(key, "_SERVICE_PORT") ||
		strings.Contains(key, "_SERVICE_PORT_") || kubeServiceLinkPort(key)
}

// kubeServiceLinkPort matches FOO_PORT_<n>_TCP, FOO_PORT_<n>_TCP_ADDR,
// FOO_PORT_<n>_TCP_PORT, FOO_PORT_<n>_TCP_PROTO and their UDP twins: the docker
// links kube still emulates. A bare FOO_PORT is decided by its VALUE (see
// envLines): "tcp://…" is a link, "3000" is the application's.
func kubeServiceLinkPort(key string) bool {
	i := strings.Index(key, "_PORT_")
	if i < 0 {
		return false
	}
	rest := key[i+len("_PORT_"):]
	j := 0
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	if j == 0 {
		return false
	}
	rest = rest[j:]
	return rest == "_TCP" || rest == "_UDP" || strings.HasPrefix(rest, "_TCP_") || strings.HasPrefix(rest, "_UDP_")
}

// envLines renders "KEY=VALUE" lines from raw environ entries, dropping the
// excluded keys, malformed entries and duplicates (last one wins, as execve
// does), sorted so the answer is stable for the tests and the eye.
func envLines(raw []string) []string {
	seen := map[string]string{}
	var order []string
	for _, kv := range raw {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || envExcluded(k) {
			continue
		}
		if strings.HasSuffix(k, "_PORT") && (strings.HasPrefix(v, "tcp://") || strings.HasPrefix(v, "udp://")) {
			continue // a kube service link, not the application's own port
		}
		if _, dup := seen[k]; !dup {
			order = append(order, k)
		}
		seen[k] = v
	}
	sort.Strings(order)
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+seen[k])
	}
	return out
}

// procEnviron parses the NUL-separated content of /proc/<pid>/environ.
func procEnviron(b []byte) []string {
	var out []string
	for _, kv := range strings.Split(string(b), "\x00") {
		// What a stand-in's container carries for itself is not the workload's,
		// and its token is nobody else's business.
		if kv != "" && !strings.HasPrefix(kv, standinEnvPrefix) {
			out = append(out, kv)
		}
	}
	return out
}

// leaveOutImagePaths drops the variables only the IMAGE sets whose value is an
// absolute path, and returns their names, sorted. Such a value names a file of
// the image (distroless's SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt, a
// base image's CONFIG_DIR) that is not on the developer's machine, and handed
// to the local process it breaks what it configures: TLS in Python, curl and
// OpenSSL fails on a CA bundle that is not there, where without the variable
// they use the machine's own. Two exceptions. A path under a mount plug hands
// over (mounts: the workload's file mounts and data volumes) stays, and the
// client repoints it as it repoints the spec's. A variable the spec, the
// Compose file or the service sets stays whatever it says: it is the
// workload's configuration, not its base image's, and a spec SSL_CERT_FILE
// naming a mounted CA is the case that must arrive. imageOnly tells the two
// apart, per backend.
func leaveOutImagePaths(env []string, imageOnly func(k, v string) bool, mounts []string) (kept, left []string) {
	seen := map[string]bool{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.HasPrefix(v, "/") && !envExcluded(k) && !underMount(v, mounts) && imageOnly(k, v) {
			if !seen[k] {
				seen[k] = true
				left = append(left, k)
			}
			continue
		}
		kept = append(kept, kv)
	}
	sort.Strings(left)
	return kept, left
}

// underMount: v is one of the paths, or under one.
func underMount(v string, mounts []string) bool {
	for _, m := range mounts {
		m = strings.TrimRight(m, "/")
		if v == m || strings.HasPrefix(v, m+"/") {
			return true
		}
	}
	return false
}

// imageOnlyByValue is the rule where the image's ENV is known: a key the image
// declares, holding the image's very value, that the declared variables
// (spec) do not name. A key the spec sets to the image's own value is the
// spec's, and is kept.
func imageOnlyByValue(image map[string]string, spec map[string]bool) func(k, v string) bool {
	return func(k, v string) bool {
		iv, ok := image[k]
		return ok && iv == v && !spec[k]
	}
}

// envMapOf reads KEY=VALUE entries into a map, the last one winning.
func envMapOf(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// envKeysOf is the set of keys KEY=VALUE entries declare.
func envKeysOf(env []string) map[string]bool {
	m := map[string]bool{}
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			m[k] = true
		}
	}
	return m
}

// noteLeftOut says, once, which variables leaveOutImagePaths dropped.
func noteLeftOut(name string, left []string) {
	if len(left) > 0 {
		envNote("note: %s: left out %s: set by the image to a path of the image, which is not on your machine", name, strings.Join(left, ", "))
	}
}
