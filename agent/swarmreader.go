package agent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
)

// Reading a Swarm service's secrets, and what its image declares.
//
// A Swarm secret is a tmpfs file inside a task, invisible to the archive API,
// and the agent used to read it with `ls` and `cat` exec'd in a running task of
// the workload. Three cases had nothing to read that way: an image without a
// shell (distroless), a task on another node than the agent's (the local
// daemon cannot exec there), and a takeover, which scales the service to zero
// and leaves no task at all. The last one was papered over by reading the
// secrets at park time and keeping them in clear on the agent's disk.
//
// A READER SERVICE replaces all of it. Swarm hands a secret to any task that
// declares it, on any node, whether or not the workload runs: so the agent
// creates one service of its own, its own image (which has `plug-agent cat` and
// `plug-agent ls`, helperread.go), carrying the workload's secrets exactly as
// the workload's spec declares them, placed on the agent's own node so the
// local daemon reaches its container. It reads them there with the same
// readMountedFiles every backend uses, and removes the service at once.
// Nothing is kept: the secrets live in that container for the seconds of the
// read, and nowhere on the agent's disk. A service that declares no secret
// (the common case) costs nothing: no reader is started.
//
// The image's own ENV is the other thing a service spec does not carry: a
// container's inspect already merges it in, a service's spec does not. It is
// read from a task's container when one runs on this node, else from the
// image itself when this node has it (swarmEnvOf).

const (
	// readerOwnerLabel names the agent that started a reader, as
	// mountOwnerLabel does for a helper: said in the sweep's note.
	readerOwnerLabel = "plug.reader.owner"
)

// swarmReaderWait bounds the wait for the reader's task to run, and
// swarmReaderPoll is how often it is asked. Vars so a test can shorten them.
var (
	swarmReaderWait = readerWait
	swarmReaderPoll = 300 * time.Millisecond
)

// swarmLocalNodeID is the Swarm node id of the daemon the agent talks to:
// where a reader must run for dockerExec to reach it.
func swarmLocalNodeID() (string, error) {
	var info struct {
		Swarm struct {
			NodeID string `json:"NodeID"`
		} `json:"Swarm"`
	}
	if _, err := dockerAPI("GET", "/info", nil, &info); err != nil {
		return "", err
	}
	if info.Swarm.NodeID == "" {
		return "", fmt.Errorf("the daemon reports no Swarm node id")
	}
	return info.Swarm.NodeID, nil
}

// swarmSecretMounts is where a reader carrying these secrets finds them: the
// conventional /run/secrets for every bare target, and each absolute target
// as the file it is. Not the directory of an absolute target: in the reader
// that directory is the agent image's own, and its other files are not the
// workload's.
func swarmSecretMounts(secrets []json.RawMessage) []string {
	bare := false
	var abs []string
	for _, raw := range secrets {
		var s struct {
			SecretName string `json:"SecretName"`
			File       *struct {
				Name string `json:"Name"`
			} `json:"File"`
		}
		if json.Unmarshal(raw, &s) != nil {
			continue
		}
		target := s.SecretName
		if s.File != nil && s.File.Name != "" {
			target = s.File.Name
		}
		if !strings.HasPrefix(target, "/") {
			bare = true
			continue
		}
		abs = append(abs, path.Clean(target))
	}
	var mounts []string
	if bare {
		mounts = append(mounts, secretsMount)
	}
	for _, a := range abs {
		if bare && strings.HasPrefix(a, secretsMount+"/") {
			continue // already under the walk of /run/secrets
		}
		mounts = append(mounts, a)
	}
	return mounts
}

// swarmReaderSpec is the reader service: one task of the agent's image doing
// nothing (`plug-agent hold`) but carry the workload's secrets, copied as the
// workload declares them (id, name, target, owner, mode), on the agent's node.
// Root, so a secret whose mode only its owner may read is read all the same.
// No network and no endpoint: nothing dials it, it is only exec'd. Never
// restarted: a task that fails says why once, and the read gives up with it.
// The labels are the sweep's: a reader left by a verb that died is removed
// once it has expired (swarmReaderServices).
func swarmReaderSpec(service, of, owner, node, image string, secrets []json.RawMessage, expires time.Time) map[string]any {
	return map[string]any{
		"Name": service,
		"Labels": map[string]string{
			readerLabel:      "1",
			readerOfLabel:    of,
			readerOwnerLabel: owner,
			readerExpiresAnn: strconv.FormatInt(expires.Unix(), 10),
		},
		"TaskTemplate": map[string]any{
			"ContainerSpec": map[string]any{
				"Image":   image,
				"Command": []string{agentBinary, "hold"},
				"User":    "0:0",
				"Secrets": secrets,
			},
			"Placement":     map[string]any{"Constraints": []string{"node.id==" + node}},
			"RestartPolicy": map[string]any{"Condition": "none"},
		},
		"Mode": map[string]any{"Replicated": map[string]any{"Replicas": 1}},
	}
}

// swarmReaderName is a fresh name per read: two sessions reading the same
// workload at once each get their own reader.
func swarmReaderName(of string) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fitClusterName("plug-read-" + of + "-" + hex.EncodeToString(b))
}

// swarmReadSecrets reads the secrets a service declares through a reader
// service (see the top of this file) and returns the files by absolute path,
// the mounts that gave at least one, and a note per mount or file that could
// not be read, shaped as readMountedFiles shapes them so the client says them
// the same way. The reader is removed before this returns, whatever happened.
func swarmReadSecrets(of string, secrets []json.RawMessage, self selfInfo) (map[string][]byte, []string, []string) {
	mounts := swarmSecretMounts(secrets)
	if len(mounts) == 0 {
		return nil, nil, nil
	}
	fail := func(err error) (map[string][]byte, []string, []string) {
		var notes []string
		for _, m := range mounts {
			notes = append(notes, fmt.Sprintf("%s: not read (a reader service on the agent's node: %v)", m, err))
		}
		return nil, nil, notes
	}
	node, err := swarmLocalNodeID()
	if err != nil {
		return fail(err)
	}
	spec := swarmReaderSpec(swarmReaderName(of), of, self.owner(), node,
		pinnedImage(mountImage(self.image)), secrets, time.Now().Add(readerTTL))
	var created struct {
		ID string `json:"ID"`
	}
	if _, err := dockerAPI("POST", "/services/create", spec, &created); err != nil {
		return fail(err)
	}
	if created.ID == "" {
		return fail(fmt.Errorf("the manager answered without a service id"))
	}
	defer func() { _, _ = dockerAPI("DELETE", "/services/"+created.ID, nil, nil) }()
	container, err := swarmReaderContainer(created.ID, swarmReaderWait)
	if err != nil {
		return fail(err)
	}
	run := func(argv ...string) ([]byte, error) {
		return dockerExec(container, append([]string{agentBinary}, argv...))
	}
	return readMountedFiles(run, mounts)
}

// swarmReaderContainer waits for the reader's task to run and returns its
// container. A task Swarm turned down (a secret that is gone, an image the
// node cannot get) ends the wait at once with Swarm's own words; one that is
// still pending when the wait ends says the last thing Swarm said of it.
func swarmReaderContainer(serviceID string, wait time.Duration) (string, error) {
	deadline := time.Now().Add(wait)
	last := "no task yet"
	for {
		var tasks []struct {
			Status struct {
				State           string `json:"State"`
				Message         string `json:"Message"`
				Err             string `json:"Err"`
				ContainerStatus struct {
					ContainerID string `json:"ContainerID"`
				} `json:"ContainerStatus"`
			} `json:"Status"`
		}
		if _, err := dockerAPI("GET", "/tasks?filters="+dockerFilters(map[string][]string{"service": {serviceID}}), nil, &tasks); err != nil {
			last = err.Error()
		}
		for _, t := range tasks {
			st := t.Status
			why := firstNonEmpty(st.Err, st.Message, st.State)
			switch st.State {
			case "running":
				if st.ContainerStatus.ContainerID != "" {
					return st.ContainerStatus.ContainerID, nil
				}
			case "rejected", "failed", "complete", "shutdown", "orphaned", "remove":
				return "", fmt.Errorf("its task is %s: %s", st.State, why)
			}
			last = st.State + ": " + why
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("its task did not run within %s (%s)", wait, last)
		}
		time.Sleep(swarmReaderPoll)
	}
}

// swarmReaderServices is the readers as the sweep sees them: one still within
// its expiry is a read in progress, whoever started it, and is left alone;
// past it, it is a verb's that died before removing it, and goes. Its expiry
// is the only rule, as for the Kubernetes reader pods: no session owns it.
func swarmReaderServices(now time.Time) sweepTarget {
	return func() []sweepItem {
		list, err := swarmObjectsLabelled("services", readerLabel)
		if err != nil {
			return nil
		}
		items := make([]sweepItem, 0, len(list))
		for _, s := range list {
			id, name, owner := s.ID, s.Spec.Name, s.Spec.Labels[readerOwnerLabel]
			exp, perr := strconv.ParseInt(s.Spec.Labels[readerExpiresAnn], 10, 64)
			items = append(items, sweepItem{
				live: func() bool { return perr == nil && now.Unix() < exp },
				drop: func() {
					gcNote("removed the reader service %s (started by %s): it outlived its read", name, firstNonEmpty(owner, "an unknown agent"))
					_, _ = dockerAPI("DELETE", "/services/"+id, nil, nil)
				},
			})
		}
		return items
	}
}

// swarmEnvOf is a service's environment as its task gets it: the spec's
// variables over the image's own ENV, less a variable only the image sets to
// a path of the image (leaveOutImagePaths). A task of it running on this node has
// that merge in its container's Config.Env, which is the truth and wins.
// Otherwise (parked, or running elsewhere) the image's Config.Env is read
// from this node's daemon and the spec merged over it, as Docker merges them.
// The image is never pulled: the agent holds no registry credentials, and a
// pull for a variable is not worth one. An image this node does not have
// leaves the spec's variables alone, and the note says what is missing.
// ok is false when the service could not be read at all.
func swarmEnvOf(name string, own *swarmOwner) (env []string, ok bool) {
	var s struct {
		Spec struct {
			TaskTemplate struct {
				ContainerSpec struct {
					Image   string   `json:"Image"`
					Env     []string `json:"Env"`
					Secrets []struct {
						File struct {
							Name string `json:"Name"`
						} `json:"File"`
					} `json:"Secrets"`
					Configs []struct {
						File struct {
							Name string `json:"Name"`
						} `json:"File"`
					} `json:"Configs"`
					Mounts []struct {
						Target string `json:"Target"`
					} `json:"Mounts"`
				} `json:"ContainerSpec"`
			} `json:"TaskTemplate"`
		} `json:"Spec"`
	}
	if code, err := dockerAPI("GET", "/services/"+own.id, nil, &s); err != nil || code != 200 {
		return nil, false
	}
	cs := s.Spec.TaskTemplate.ContainerSpec
	imgEnv, _, found := swarmImageConfig(cs.Image)
	// What plug hands over of the service: its secrets and configs (files-of)
	// and its volumes (the live mount), at their paths in the task.
	handed := []string{secretsMount}
	for _, x := range cs.Secrets {
		handed = append(handed, swarmFileTarget(x.File.Name, secretsMount))
	}
	for _, x := range cs.Configs {
		handed = append(handed, swarmFileTarget(x.File.Name, ""))
	}
	for _, m := range cs.Mounts {
		handed = append(handed, m.Target)
	}
	leave := func(env []string) []string {
		if !found {
			return env
		}
		kept, left := leaveOutImagePaths(env, imageOnlyByValue(envMapOf(imgEnv), envKeysOf(cs.Env)), handed)
		noteLeftOut(name, left)
		return kept
	}
	if env, ok := swarmLocalTaskEnv(own.id); ok {
		return leave(env), true
	}
	if found {
		return leave(mergeEnv(imgEnv, cs.Env)), true
	}
	envNote("note: %s: the ENV its image declares could not be read: no task of it runs on the agent's node, "+
		"and the image (%s) is not there, so only the variables of the service spec are given", name, cs.Image)
	return cs.Env, true
}

// swarmFileTarget is where Swarm puts a secret or a config file: an absolute
// target as it is, a bare name under root ("/" for a config).
func swarmFileTarget(name, root string) string {
	if strings.HasPrefix(name, "/") {
		return name
	}
	return root + "/" + name
}

// swarmLocalTaskEnv is Config.Env of a running task's container that this
// node's daemon has: a task on another node answers 404 here, and is passed.
func swarmLocalTaskEnv(serviceID string) ([]string, bool) {
	var tasks []struct {
		Status struct {
			State           string `json:"State"`
			ContainerStatus struct {
				ContainerID string `json:"ContainerID"`
			} `json:"ContainerStatus"`
		} `json:"Status"`
	}
	filter := dockerFilters(map[string][]string{"service": {serviceID}, "desired-state": {"running"}})
	if _, err := dockerAPI("GET", "/tasks?filters="+filter, nil, &tasks); err != nil {
		return nil, false
	}
	for _, t := range tasks {
		id := t.Status.ContainerStatus.ContainerID
		if t.Status.State != "running" || id == "" {
			continue
		}
		var insp struct {
			Config struct {
				Env []string `json:"Env"`
			} `json:"Config"`
		}
		if code, err := dockerAPI("GET", "/containers/"+id+"/json", nil, &insp); err == nil && code == 200 {
			return insp.Config.Env, true
		}
	}
	return nil, false
}

// swarmImageConfig is the Config an image declares (its ENV and USER), from
// this node's daemon only. Swarm pins a service's image as
// repo:tag@sha256:digest; the daemon is asked for that whole reference first,
// then for repo@digest. Either resolves once a task of the service has pulled
// the image on this node, which records the digest. The tag alone is never
// asked: it may name another image by now, and the wrong ENV is worse than
// none (an image brought in by `docker load` carries no digest, and is not
// found, which the caller says).
func swarmImageConfig(ref string) (env []string, user string, found bool) {
	if ref == "" {
		return nil, "", false
	}
	refs := []string{ref}
	if i := strings.Index(ref, "@sha256:"); i > 0 {
		repo := ref[:i]
		if j := strings.LastIndex(repo, ":"); j > strings.LastIndex(repo, "/") {
			refs = append(refs, repo[:j]+ref[i:])
		}
	}
	for _, r := range refs {
		var img struct {
			Config struct {
				Env  []string `json:"Env"`
				User string   `json:"User"`
			} `json:"Config"`
		}
		if code, err := dockerAPI("GET", "/images/"+r+"/json", nil, &img); err == nil && code == 200 {
			return img.Config.Env, img.Config.User, true
		}
	}
	return nil, "", false
}

// mergeEnv is the daemon's own merge of a container's variables with its
// image's (mergeAndVerifyConfig): the container's, in their order, then each
// of the image's whose key the container does not set. Read off a real task:
// its inspect lists the spec's SSL_CERT_FILE first, then the image's PATH.
func mergeEnv(image, over []string) []string {
	key := func(kv string) string { k, _, _ := strings.Cut(kv, "="); return k }
	set := map[string]bool{}
	out := make([]string, 0, len(image)+len(over))
	for _, kv := range over {
		set[key(kv)] = true
		out = append(out, kv)
	}
	for _, kv := range image {
		if !set[key(kv)] {
			out = append(out, kv)
		}
	}
	return out
}

// swarmDeclaredIDs is who a Swarm workload declares it runs as, for the mount
// helper, when its process could not be read (status ""): the spec's User
// when it sets one, which overrides the image's, else the USER of the image,
// read from this node's daemon. A distroless image declares its user in the
// image alone, and has no `cat` to read /proc/1/status with. Numeric ids
// only, as declaredIDs reads them: a name needs the image's /etc/passwd.
func swarmDeclaredIDs(w swarmWorkload, status string) helperIDs {
	if status != "" || strings.TrimSpace(w.user) != "" {
		return declaredIDs(w.user)
	}
	if _, user, found := swarmImageConfig(w.image); found {
		return declaredIDs(user)
	}
	return helperIDs{}
}
