package agent

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The mounts worth projecting are the secret/configMap/projected ones, and the
// ServiceAccount token the kubelet injects into every pod is NOT one: its token
// and API CA are the cluster's own credentials, useless outside and a needless
// thing to copy to a laptop - dropped exactly as envExcluded drops KUBERNETES_*.
func TestProjectableMountsKeepsSecretsAndDropsServiceAccount(t *testing.T) {
	vols := []k8sVolume{
		{Name: "tls", Secret: json.RawMessage(`{"secretName":"canopydb-tls"}`)},
		{Name: "cfg", ConfigMap: json.RawMessage(`{"name":"app-cfg"}`)},
		{Name: "kube-api-access", Projected: json.RawMessage(`{"sources":[{"serviceAccountToken":{}}]}`)},
		{Name: "scratch"}, // emptyDir: no content to project
	}
	mounts := []k8sMount{
		{Name: "tls", MountPath: "/certificates"},
		{Name: "cfg", MountPath: "/etc/app"},
		{Name: "kube-api-access", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount"},
		{Name: "scratch", MountPath: "/tmp/work"},
	}
	got := projectableMounts(vols, mounts)
	want := []string{"/certificates", "/etc/app"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// A projected volume mounted somewhere OTHER than the SA path is real app
// config and is kept; the SA exclusion is by mount path, not by volume kind.
func TestProjectableMountsKeepsAppProjectedVolume(t *testing.T) {
	vols := []k8sVolume{{Name: "conf", Projected: json.RawMessage(`{"sources":[{"configMap":{"name":"c"}}]}`)}}
	mounts := []k8sMount{{Name: "conf", MountPath: "/etc/conf"}}
	if got := projectableMounts(vols, mounts); !reflect.DeepEqual(got, []string{"/etc/conf"}) {
		t.Fatalf("a projected app-config mount must be kept, got %v", got)
	}
}

func namesIn(t *testing.T, tb []byte) []string {
	t.Helper()
	var out []string
	tr := tar.NewReader(bytes.NewReader(tb))
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		out = append(out, h.Name)
	}
	return out
}

// fakeRun answers ls and cat from a script: argv joined by spaces to stdout,
// or to the error the command fails with. Anything unscripted fails, so a
// command the reader should never have sent shows up as a note.
func fakeRun(out map[string]string, fail map[string]string) execFunc {
	return func(argv ...string) ([]byte, error) {
		cmd := strings.Join(argv, " ")
		if why, ok := fail[cmd]; ok {
			return nil, execFailure{why}
		}
		if o, ok := out[cmd]; ok {
			return []byte(o), nil
		}
		return nil, execFailure{"unscripted: " + cmd}
	}
}

// What a failed command wrote is not its answer, and an empty output from one
// that succeeded is (an empty file read with cat); k8sExec, for the readers
// that need something, still refuses an empty one.
func TestK8sExecTellsAFailedCommandFromAnEmptyOne(t *testing.T) {
	fa := newFakeAPIServer(t, testNS, testPodIP)
	seedK8sWorkload(fa, nil, nil)
	fa.execFails("tar -c -f - /etc/tls", string(make([]byte, 1024)), "tar: /etc/tls: Cannot stat: Function not implemented")
	fa.execAnswers("cat /etc/empty", "")
	if out, _, err := k8sExecOutput(testNS, "db-0", "db", "tar", "-c", "-f", "-", "/etc/tls"); err == nil || out != nil ||
		!strings.Contains(err.Error(), "Function not implemented") {
		t.Fatalf("a failed tar: out of %d bytes, err %v", len(out), err)
	}
	if out, _, err := k8sExecOutput(testNS, "db-0", "db", "cat", "/etc/empty"); err != nil || len(out) != 0 {
		t.Fatalf("an empty file: out %q, err %v", out, err)
	}
	if _, _, err := k8sExec(testNS, "db-0", "db", "cat", "/etc/empty"); err == nil {
		t.Fatal("k8sExec took an empty output for an answer")
	}
}
