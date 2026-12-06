package agent

import (
	"encoding/json"
	"strings"
)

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
// process outside it and a needless thing to hand to a laptop - exactly as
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

// execFunc runs argv in a container and returns its stdout, or why it could
// not.
type execFunc func(argv ...string) ([]byte, error)

// secretsMount is where both Compose (its `secrets:`) and Swarm mount a secret,
// and the one place the Docker side serves secret files from: a bounded,
// conventional location, never a whole data volume.
const secretsMount = "/run/secrets"
