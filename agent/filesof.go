package agent

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
)

// files-of hands a plugged process the SECRET and CONFIGMAP files a workload
// has MOUNTED, the companion of env-of for what does not live in a variable: a
// CA bundle, a keystore, a config file. The agent reads them where they are,
// with the same exec it uses for the environment (no `get secrets`), through
// the archive API on Docker, and on Swarm in a reader service that declares the
// same secrets (swarmreader.go), and streams them as a tar it builds itself.
// The client materialises them locally and points the process at them.
//
// A COPY, once at session start: what the kubelet changes afterwards (a
// Secret or ConfigMap updated, a projected token renewed) is not seen, and the
// copy sits in clear in a temp directory for the session. On Kubernetes the
// files are served LIVE instead, by the workload's share (mountworkload.go),
// and this verb is the fallback where the share cannot be had (an agent or a
// client before it, a clone that cannot start, a share the developer's OS
// cannot mount); on Docker and Swarm it is the way: a Swarm secret is
// immutable, and a Compose secret is a file of the host.
//
// The reply is JSON: the absolute mount paths that were read (so the client can
// repoint the variables that name them), the tar, base64'd so it rides the same
// text protocol as every other verb, the "error:" convention and the version
// negotiation intact, and a note for each mount, or file, that could not be
// read, which the client prints. An agent that does not know the verb answers
// "unknown command" and the client simply materialises nothing.
type filesReply struct {
	Paths []string `json:"paths"`
	Tar   string   `json:"tar"` // base64 of a tar of Paths, empty when there is nothing
	Notes []string `json:"notes,omitempty"`
}

func filesReplyJSON(paths []string, tar []byte, notes []string) string {
	if paths == nil {
		paths = []string{}
	}
	b, _ := json.Marshal(filesReply{Paths: paths, Tar: base64.StdEncoding.EncodeToString(tar), Notes: notes})
	return string(b)
}

// k8sVolume and k8sMount are the slivers of a pod spec the readers of a
// workload use: which volumes carry secret/configMap/projected content
// (projectableMounts), which carry a claim (pickClaim), and where each is
// mounted.
type k8sVolume struct {
	Name        string          `json:"name"`
	Secret      json.RawMessage `json:"secret"`
	ConfigMap   json.RawMessage `json:"configMap"`
	Projected   json.RawMessage `json:"projected"`
	DownwardAPI json.RawMessage `json:"downwardAPI"`
	PVC         *struct {
		ClaimName string `json:"claimName"`
	} `json:"persistentVolumeClaim"`
}

type k8sMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
}

// projectableMounts returns the mount paths worth handing over: those backed by
// a secret, configMap, projected or downwardAPI volume. It DROPS the ServiceAccount token
// mount (/var/run/secrets/kubernetes.io/...) the kubelet injects into every pod
// - the token and the API CA are the cluster's own credentials, of no use to a
// process outside it and a needless thing to copy onto a laptop - exactly as
// envExcluded drops KUBERNETES_* from the environment.
func projectableMounts(vols []k8sVolume, mounts []k8sMount) []string {
	backed := map[string]bool{}
	for _, v := range vols {
		if len(v.Secret) > 0 || len(v.ConfigMap) > 0 || len(v.Projected) > 0 || len(v.DownwardAPI) > 0 {
			backed[v.Name] = true
		}
	}
	var out []string
	for _, m := range mounts {
		if backed[m.Name] && !isServiceAccountMount(m.MountPath) {
			out = append(out, m.MountPath)
		}
	}
	return out
}

func isServiceAccountMount(path string) bool {
	return path == "/var/run/secrets/kubernetes.io/serviceaccount" ||
		strings.HasPrefix(path, "/var/run/secrets/kubernetes.io/")
}

// doFilesOf answers the mounted secret/configMap files of the workload behind
// <name>. Anything it cannot reach (no pod, no exec) answers an empty set, which
// the client materialises as nothing - the env-of note already told the
// operator why; a mount it reaches and cannot read is named in a note.
func doFilesOf(cmd []string) {
	if len(cmd) != 2 || !nameRe.MatchString(cmd[1]) {
		answer("error: usage: files-of <name>")
	}
	name := cmd[1]
	var paths, notes []string
	var tarball []byte
	switch {
	case k8sAvailable():
		paths, tarball, notes = k8sFilesOf(k8sNamespace(), name)
	case dockerAvailable():
		paths, tarball, notes = dockerFilesOf(name)
	}
	answer("%s", filesReplyJSON(paths, tarball, notes))
}

// execFunc runs argv in the workload's container and returns its stdout, or
// why it could not: the one thing readMountedFiles needs from a backend.
type execFunc func(argv ...string) ([]byte, error)

// readMountedFiles reads every file under each mount with the two commands an
// image is likeliest to carry: `ls` to list a directory, `cat` to read a file.
// Not the image's tar: it is a third tool to depend on, and one that breaks on
// its own (an amd64 image's GNU tar 1.35 answers ENOSYS to every stat under an
// x86 emulator, then still writes a valid, empty archive).
//
// `ls -L` follows links, so the kubelet's atomic-writer layout reads as plain
// files: a mounted key is a link to ..data/<key>, ..data a link to a dated
// directory, and the ..-prefixed entries, which no key may start with, are
// skipped. `cat` follows the key's link to its content. A subPath mount is a
// file, which `ls` answers with its own path. Directories (an item whose path
// has a slash) are walked, to a bound a link loop cannot pass.
//
// It returns the files by absolute path, the mounts that gave at least one,
// and a note for each mount or file that could not be read, with the command's
// own reason (distroless: no ls, no cat).
func readMountedFiles(run execFunc, mounts []string) (files map[string][]byte, read, notes []string) {
	type entry struct{ mount, path string }
	var todo []entry
	var list func(mount, dir string, depth int)
	list = func(mount, dir string, depth int) {
		out, err := run("ls", "-1ApL", dir)
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s: not read (%v)", dir, err))
			return
		}
		names := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
		if len(names) == 1 && names[0] == dir {
			todo = append(todo, entry{mount, dir}) // a file mounted on its own
			return
		}
		for _, n := range names {
			switch {
			case n == "" || strings.HasPrefix(n, ".."):
			case strings.HasSuffix(n, "/"):
				if depth < 8 {
					list(mount, path.Join(dir, n), depth+1)
				}
			default:
				todo = append(todo, entry{mount, path.Join(dir, n)})
			}
		}
	}
	for _, m := range mounts {
		list(m, m, 0)
	}
	// One exec per file, eight at a time: a mount is a handful of keys, and a
	// ConfigMap of fifty costs well under a second this way.
	contents := make([][]byte, len(todo))
	errs := make([]error, len(todo))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, e := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			contents[i], errs[i] = run("cat", e.path)
		}()
	}
	wg.Wait()
	files = map[string][]byte{}
	gave := map[string]bool{}
	for i, e := range todo {
		if errs[i] != nil {
			notes = append(notes, fmt.Sprintf("%s: not read (%v)", e.path, errs[i]))
			continue
		}
		files[e.path] = contents[i]
		gave[e.mount] = true
	}
	for _, m := range mounts {
		if gave[m] {
			read = append(read, m)
		}
	}
	return files, read, notes
}

// secretsMount is where both Compose (its `secrets:`) and Swarm mount a secret,
// and the one place the Docker side projects from: a bounded, conventional
// location, never a whole data volume.
const secretsMount = "/run/secrets"

// dockerFilesOf reads the parked container's mounted secret files. The parked
// container is stopped, but /containers/{id}/archive reads a stopped
// filesystem, so its /run/secrets tars out all the same. The container is found
// by the parking receipt the signpost carries, as dockerEnvOf finds it. No
// exec anywhere, so an image without a shell (distroless) gives its files the
// same. Only Swarm says why a file was not read: there the secrets go through
// a reader service, which can fail on its own.
func dockerFilesOf(name string) ([]string, []byte, []string) {
	self, err := dockerSelf()
	if err != nil {
		return nil, nil, nil
	}
	if self.service != "" && swarmManager() {
		return swarmFilesOf(name, self)
	}
	// The parked (stopped) container first, then the running one a --env-of
	// names but no one parked - the same candidates env-of reads, so a mounted
	// file is found whether the workload was taken over or only borrowed.
	for _, id := range dockerNameCandidates(name, self) {
		if raw, code, err := dockerArchive(id, secretsMount); err == nil && code == 200 {
			return []string{secretsMount}, rerootTar(raw, secretsMount), nil
		}
	}
	return nil, nil, nil
}

// swarmFilesOf hands over both a Swarm service's CONFIGS and its SECRETS. A
// config is readable through the API (docker config inspect returns the data),
// so it is read here and now. A SECRET is not: it is a file only inside a task
// that declares it, and it is read in a reader service of the agent's own that
// declares the same secrets (swarmReadSecrets, swarmreader.go). That works
// whether the workload runs (--env-of), runs on another node, has no shell, or
// was scaled to zero by a takeover. Between them a Swarm service's mounted
// files come through whichever way they were mounted.
func swarmFilesOf(name string, self selfInfo) ([]string, []byte, []string) {
	own := swarmWorkloadOwner(name, self)
	if own == nil {
		return nil, nil, nil
	}
	var s struct {
		Spec struct {
			TaskTemplate struct {
				ContainerSpec struct {
					Configs []struct {
						ConfigID string `json:"ConfigID"`
						File     struct {
							Name string `json:"Name"`
						} `json:"File"`
					} `json:"Configs"`
					// The secrets as declared, kept whole: the reader carries
					// them exactly so.
					Secrets []json.RawMessage `json:"Secrets"`
				} `json:"ContainerSpec"`
			} `json:"TaskTemplate"`
		} `json:"Spec"`
	}
	if code, err := dockerAPI("GET", "/services/"+own.id, nil, &s); err != nil || code != 200 {
		return nil, nil, nil
	}
	files := map[string][]byte{}
	var paths []string
	for _, c := range s.Spec.TaskTemplate.ContainerSpec.Configs {
		target := c.File.Name
		if target == "" {
			continue
		}
		if !strings.HasPrefix(target, "/") {
			target = "/" + target // Swarm's default mount root when the target is bare
		}
		// GET /configs/{id} returns ONE Config object, not a list (that is
		// GET /configs). Decoding it into a slice failed silently and the file
		// never came through - the e2e's Swarm leg caught it.
		var ci struct {
			Spec struct {
				Data string `json:"Data"`
			} `json:"Spec"`
		}
		if code, err := dockerAPI("GET", "/configs/"+c.ConfigID, nil, &ci); err != nil || code != 200 {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(ci.Spec.Data)
		if err != nil {
			continue
		}
		files[target] = data
		paths = append(paths, target)
	}
	// The secrets, and the mounts they gave (/run/secrets, an absolute
	// target) added to the paths so the client repoints the variables that
	// name them.
	var notes []string
	if secrets := s.Spec.TaskTemplate.ContainerSpec.Secrets; len(secrets) > 0 {
		got, read, rnotes := swarmReadSecrets(name, secrets, self)
		for p, data := range got {
			files[p] = data
		}
		paths = append(paths, read...)
		notes = rnotes
	}
	if len(paths) == 0 {
		return nil, nil, notes
	}
	return paths, tarFromFiles(files), notes
}

// rerootTar rewrites a tar produced for a single path (its members rooted at the
// path's basename, as the Docker archive API returns them) so each member sits
// on its ABSOLUTE path minus the leading slash - the shape `tar cf - /p` gives
// and the client's untar expects (it re-anchors under the temp dir). So archive
// of /run/secrets, whose members read "secrets/foo", comes back "run/secrets/foo".
func rerootTar(in []byte, dest string) []byte {
	prefix := strings.TrimPrefix(path.Dir(dest), "/") // "/run/secrets" -> "run"
	tr := tar.NewReader(bytes.NewReader(in))
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return in // unreadable: hand it back untouched rather than lose it
		}
		h.Name = path.Join(prefix, h.Name)
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeDir {
			tw.WriteHeader(h)
			io.Copy(tw, tr)
		}
	}
	tw.Close()
	return out.Bytes()
}

// tarFromFiles builds a tar whose members are the given absolute paths (leading
// slash dropped, as tar stores them) with the given contents - the Swarm path,
// where the agent has the bytes in hand rather than a tar to re-root.
func tarFromFiles(files map[string][]byte) []byte {
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	for p, data := range files {
		tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(p, "/"), Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg})
		tw.Write(data)
	}
	tw.Close()
	return out.Bytes()
}

// k8sFilesOf finds the running pod behind the parked Service, selects its
// projectable mounts, and reads them out of the container (readMountedFiles).
// It returns the mounts read, the tar, and a note per mount or file it could
// not read; finding no pod is an empty set rather than an error, since files
// are a best-effort addition to the environment, never the thing that fails a
// session.
func k8sFilesOf(ns, name string) ([]string, []byte, []string) {
	sel, _, err := k8sWorkloadSelector(ns, name)
	if err != nil || len(sel) == 0 {
		return nil, nil, nil
	}
	pods, _, err := k8sPodsSelected(ns, sel)
	if err != nil {
		return nil, nil, nil
	}
	for _, p := range pods {
		if p.Status.Phase != "Running" || len(p.Spec.Containers) == 0 {
			continue
		}
		c := p.Spec.Containers[0]
		mounts := projectableMounts(p.Spec.Volumes, c.VolumeMounts)
		if len(mounts) == 0 {
			return nil, nil, nil
		}
		run := func(argv ...string) ([]byte, error) {
			out, _, err := k8sExecOutput(ns, p.Metadata.Name, c.Name, argv...)
			return out, err
		}
		files, read, notes := readMountedFiles(run, mounts)
		if len(files) == 0 && notesSayNotFound(notes) {
			// A distroless image: read the same mounts in the plug pod the
			// kubelet filled from the same spec (workloadreader.go).
			files, read, notes = k8sFilesThrough(ns, name, &p, mounts, notes)
		}
		if len(files) == 0 {
			return nil, nil, notes
		}
		return read, tarFromFiles(files), notes
	}
	return nil, nil, nil
}

// notesSayNotFound tells a read that failed because the image has no `ls`.
func notesSayNotFound(notes []string) bool {
	for _, n := range notes {
		if strings.Contains(n, "executable file not found") {
			return true
		}
	}
	return false
}

// k8sFilesThrough reads the workload's mounts in its plug pod. Its downwardAPI
// files already hold the workload's values, not the plug pod's own: the plug
// pod's items point at annotations that carry them (downwardItems). On
// failure the workload's own notes stand, with the reason the plug pod gave
// added.
func k8sFilesThrough(ns, name string, wpod *k8sWorkloadPod, mounts, notes []string) (map[string][]byte, []string, []string) {
	r, err := k8sWorkloadReader(ns, name, wpod, 0)
	if err != nil {
		return nil, nil, append(notes, fmt.Sprintf("read through a plug pod: %v", err))
	}
	return readMountedFiles(r.exec(ns), mounts)
}
