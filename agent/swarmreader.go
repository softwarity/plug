package agent

import (
	"slices"
	"strings"
)

// What a Swarm service's image declares.
//
// A service's secrets, configs and volumes reach the developer's process
// through the workload's share (mountworkload.go), which Swarm itself fills:
// the agent reads none of them. The image's own ENV is the one thing a
// service spec does not carry: a container's inspect already merges it in, a
// service's spec does not. It is read from a task's container when one runs
// on this node, else from the image itself when this node has it
// (swarmEnvOf).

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
	if code, err := swarmService(own.id, &s); err != nil || code != 200 {
		return nil, false
	}
	cs := s.Spec.TaskTemplate.ContainerSpec
	imgEnv, _, found := swarmImageConfig(cs.Image)
	// What plug hands over of the service: its secrets, its configs and
	// its volumes (the share), at their paths in the task.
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
				Env        []string `json:"Env"`
				Entrypoint []string `json:"Entrypoint"`
			} `json:"Config"`
		}
		// A stand-in's own environment is not the workload's.
		if code, err := dockerAPI("GET", "/containers/"+id+"/json", nil, &insp); err == nil && code == 200 && !slices.Contains(insp.Config.Entrypoint, standinVerb) {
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
