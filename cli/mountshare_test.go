package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// The workload's share: on a Kubernetes agent, its files and volumes mounted
// once, at a session directory R, a cluster path P being R/P; anything that
// keeps it from being mounted falls back to the volumes one by one and the
// copy, as before.

func TestParseShareReply(t *testing.T) {
	r, notes, err := parseShareReply("# /mnt/vol/conf: not served live\n" +
		"mounted host=plug-mnt-geo-1 port=445 share=vol user=plug file=/etc/tls file=/etc/app.yaml volume=/data\n")
	if err != nil || r.host != "plug-mnt-geo-1" || r.share != "vol" ||
		!reflect.DeepEqual(r.files, []string{"/etc/tls", "/etc/app.yaml"}) || !reflect.DeepEqual(r.volumes, []string{"/data"}) ||
		!reflect.DeepEqual(notes, []string{"/mnt/vol/conf: not served live"}) {
		t.Fatalf("parsed %+v notes %v err %v", r, notes, err)
	}
	for out, want := range map[string]error{
		"none":      errShareNone,
		"# x\nnone": errShareNone,
		`error: unknown command "mount-workload"`:     errShareOld,
		"error: unsupported: off Kubernetes":          errShareUnsupported,
		"mounted host=h port=445 share=vol user=plug": errShareNone,
	} {
		if _, _, err := parseShareReply(out); !errors.Is(err, want) {
			t.Errorf("%q: err %v, want %v", out, err, want)
		}
	}
	if _, _, err := parseShareReply("error: the agent's RBAC cannot create pods"); err == nil || !strings.Contains(err.Error(), "RBAC") {
		t.Errorf("an agent's refusal is the error, got %v", err)
	}
	if leaveOutArg(parseNoMount("/logs,/a")) != "/a,/logs" || leaveOutArg(mountPolicy{}) != "" {
		t.Error("leave-out argument")
	}
}

// shareAgent answers like a Kubernetes agent whose workload geo mounts a
// Secret at /etc/tls and two volumes; anything else as mountAgent does.
func shareAgent(cmd string) (string, error) {
	if strings.HasPrefix(cmd, "mount-workload geo ") {
		return "# /mnt/vol/conf: not served live, plug's own clone needs that path\n" +
			"mounted host=plug-mnt-geo-share port=445 share=vol user=plug file=/etc/tls volume=/data volume=/logs", nil
	}
	return mountAgent(cmd)
}

func TestStartMountsServesTheWorkloadAsOneShare(t *testing.T) {
	sandboxHome(t)
	// Where the fake puts a share the OS would place itself (a drive letter
	// on Windows): a directory, so the test can write into it everywhere.
	drive := filepath.Join(t.TempDir(), "drive")
	tmp := sandboxTemp(t)
	smb := installFakeSMB(t)
	inner := mountSMB
	mountSMB = func(target mountTarget, path string) (string, error) {
		if path == "" {
			path = drive
		}
		return inner(target, path)
	}
	f := fakeMountSession(shareAgent)
	installFakeSession(t, f)
	cfg := config{host: "agent.example", port: "2222", exposes: exposeSpecs("geo:80:3000"), mountPolicy: parseNoMount("/cache")}

	stop, err := startMounts(cfg)
	if err != nil {
		t.Fatalf("startMounts: %v", err)
	}
	asked := f.askedPrefixed("mount-workload ")
	if len(asked) != 1 || !strings.HasPrefix(asked[0], "mount-workload geo 40001 ") || !strings.HasSuffix(asked[0], " /cache") ||
		!hexPass.MatchString(strings.Fields(asked[0])[3]) {
		t.Fatalf("asked %v, want one mount-workload with the credential and the path left out", f.verbs())
	}
	if n := len(f.askedPrefixed("mount-volume ")) + len(f.askedPrefixed("volumes-of ")); n != 0 {
		t.Errorf("the volumes were asked for one by one as well: %v", f.verbs())
	}
	if len(smb.mounted) != 1 || smb.mounted[0].host != "plug-mnt-geo-share" {
		t.Fatalf("mounted %+v, want the share once", smb.mounted)
	}
	root := smb.at[0]
	if runtime.GOOS != "windows" && root != filepath.Join(tmp, filepath.Base(filepath.Dir(root)), "geo") {
		t.Errorf("the share is at %s, want a session directory under %s", root, tmp)
	}
	// The volumes are directories of the share; the files are recorded live.
	vm := autoMountsFor("geo")
	if len(vm) != 2 || vm[0] != (volumeMount{"/data", filepath.Join(root, "data")}) || vm[1].local != filepath.Join(root, "logs") {
		t.Errorf("autoMountsFor = %+v", vm)
	}
	sh, ok := workloadShareOf("geo")
	if !ok || sh.root != root || !reflect.DeepEqual(sh.files, []string{"/etc/tls"}) {
		t.Errorf("share %+v", sh)
	}
	// The arguments name the share: a file once it is there, a volume path
	// whether or not.
	cert := filepath.Join(root, "etc", "tls", "tls.crt")
	if err := os.MkdirAll(filepath.Dir(cert), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cert, []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Before any projection (--no-env runs none) an argument naming a file
	// keeps the pod's path: --no-env hands over nothing, as with a copy.
	if args, _ := repointArgs([]string{"/etc/tls/tls.crt"}, sessionArgSources(cfg)); args[0] != "/etc/tls/tls.crt" {
		t.Errorf("a file argument repointed with no projection: %v", args)
	}
	// The projection that follows records the files for the arguments.
	t.Setenv("PLUG_TEST_TLS", "")
	said := captureStderr(t)
	projectWorkloadEnv(&fakeExec{replies: map[string]string{"env-ofz geo": "PLUG_TEST_TLS=/etc/tls/tls.crt"}}, "geo", envPolicy{}, mountPolicy{})
	said()
	if os.Getenv("PLUG_TEST_TLS") != cert {
		t.Errorf("PLUG_TEST_TLS = %q, want %q", os.Getenv("PLUG_TEST_TLS"), cert)
	}
	args, _ := repointArgs([]string{"--ssl-cert=/etc/tls/tls.crt", "/data/tiles", "/etc/tls/absent"}, sessionArgSources(cfg))
	if want := []string{"--ssl-cert=" + cert, filepath.Join(root, "data", "tiles"), "/etc/tls/absent"}; !reflect.DeepEqual(args, want) {
		t.Errorf("args %v, want %v", args, want)
	}
	// The end of the projections forgets the files and deletes nothing: the
	// share is a mount, not a copy.
	removeProjectedFiles()
	if _, err := os.Stat(cert); err != nil {
		t.Fatalf("removeProjectedFiles deleted a file of the share: %v", err)
	}
	recs := mountRecords()
	if len(recs) != 1 || !recs[0].auto || recs[0].path != root || !strings.Contains(recs[0].spec, workloadShareVolume) {
		t.Errorf("records %+v, want the share's one", recs)
	}
	if rows := liveMounts(recs, func(int) bool { return true }, func(string) bool { return true }); len(rows) != 1 || rows[0].volume != "geo (files and volumes)" {
		t.Errorf("plug mounts shows %+v", rows)
	}

	stop()
	if !reflect.DeepEqual(smb.unmounted, []string{root}) {
		t.Errorf("unmounted %v, want the share", smb.unmounted)
	}
	if got := f.askedPrefixed("unmount-volume "); len(got) != 1 || got[0] != "unmount-volume geo "+workloadShareVolume+" 40001" {
		t.Errorf("released as %v", got)
	}
	if _, ok := workloadShareOf("geo"); ok || autoMountsFor("geo") != nil || len(mountRecords()) != 0 {
		t.Error("the share outlived the teardown")
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("the session directory was not removed: %v", entries)
	}
}

// Where there is no share to have (off Kubernetes, an agent before 2.34), the
// session takes the volumes one by one and the projection copies the files.
func TestStartMountsFallsBackFromTheShare(t *testing.T) {
	cases := []struct {
		name     string
		reply    string
		smbFails bool
		released bool
		said     string
	}{
		{name: "Docker or Swarm", reply: "error: unsupported: off Kubernetes"},
		{name: "an agent before 2.34", reply: `error: unknown command "mount-workload"`, said: "predates serving a workload's files live"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sandboxHome(t)
			sandboxTemp(t)
			smb := installFakeSMB(t)
			if tc.smbFails {
				inner := mountSMB
				mountSMB = func(target mountTarget, path string) (string, error) {
					if target.host == "plug-mnt-geo-share" {
						return "", errors.New("mount_smbfs: server rejected the connection")
					}
					return inner(target, path)
				}
			}
			f := fakeMountSession(func(cmd string) (string, error) {
				if strings.HasPrefix(cmd, "mount-workload ") {
					return tc.reply, nil
				}
				return mountAgent(cmd)
			})
			installFakeSession(t, f)
			said := captureStderr(t)
			stop, err := startMounts(config{host: "agent.example", port: "2222", exposes: exposeSpecs("geo:80:3000")})
			out := said()
			if err != nil {
				t.Fatalf("startMounts: %v", err)
			}
			defer stop()
			if got := f.askedPrefixed("mount-volume "); len(got) != 2 {
				t.Errorf("volumes asked one by one %v, want both", got)
			}
			if _, ok := workloadShareOf("geo"); ok {
				t.Error("a share recorded")
			}
			released := len(f.askedPrefixed("unmount-volume geo "+workloadShareVolume+" ")) == 1
			if released != tc.released {
				t.Errorf("share released %v, want %v: %v", released, tc.released, f.verbs())
			}
			if tc.said == "" && strings.Contains(out, "copied once") {
				t.Errorf("said %q, want nothing", out)
			}
			if tc.said != "" && (!strings.Contains(out, tc.said) || !strings.Contains(out, "its files are copied once and its volumes mounted one by one")) {
				t.Errorf("said %q, want %q and the fallback", out, tc.said)
			}
			if len(smb.at) != 2 {
				t.Errorf("mounted at %v, want the two volumes", smb.at)
			}
		})
	}
}

// A share that exists and cannot be had ends the session before anything is
// taken over, with the cause: no copy stands in for it, nothing is mounted,
// and what the agent started is given back.
func TestStartMountsStopsWhenTheShareFails(t *testing.T) {
	cases := []struct {
		name     string
		reply    string
		smbFails bool
		said     string
	}{
		{name: "the agent fails", reply: "error: the workload's share plug-mnt-geo got no address in 30s", said: "got no address"},
		{name: "this machine fails", reply: "mounted host=plug-mnt-geo-share port=445 share=vol user=plug file=/etc/tls volume=/data", smbFails: true, said: "could not be mounted here"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sandboxHome(t)
			sandboxTemp(t)
			smb := installFakeSMB(t)
			if tc.smbFails {
				inner := mountSMB
				mountSMB = func(target mountTarget, path string) (string, error) {
					if target.host == "plug-mnt-geo-share" {
						return "", errors.New("mount_smbfs: server rejected the connection")
					}
					return inner(target, path)
				}
			}
			f := fakeMountSession(func(cmd string) (string, error) {
				if strings.HasPrefix(cmd, "mount-workload ") {
					return tc.reply, nil
				}
				return mountAgent(cmd)
			})
			installFakeSession(t, f)
			said := captureStderr(t)
			stop, err := startMounts(config{host: "agent.example", port: "2222", exposes: exposeSpecs("geo:80:3000")})
			out := said()
			if err == nil {
				stop()
				t.Fatal("the session went on without the share")
			}
			if !strings.Contains(err.Error(), tc.said) || !strings.Contains(err.Error(), "could not be served live") {
				t.Errorf("error %q, want %q and that nothing is served live", err, tc.said)
			}
			if strings.Contains(out, "copied once") {
				t.Errorf("said %q: a copy stood in for the share", out)
			}
			if got := f.askedPrefixed("mount-volume "); len(got) != 0 {
				t.Errorf("volumes asked one by one %v, want none", got)
			}
			if len(f.askedPrefixed("unmount-volume geo "+workloadShareVolume+" ")) != 1 {
				t.Errorf("the share was not released: %v", f.verbs())
			}
			if len(smb.at) != 0 {
				t.Errorf("mounted at %v, want nothing", smb.at)
			}
		})
	}
}

// --dockerrun gives its container the copy and a cifs volume per volume: the
// share is never asked for.
func TestStartMountsUnderDockerrunDoesNotAskForTheShare(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	installFakeSMB(t)
	f := fakeMountSession(shareAgent)
	installFakeSession(t, f)
	stop, err := startMounts(config{host: "agent.example", port: "2222", dockerRun: true, envPolicy: envPolicy{from: "geo"}})
	if err != nil {
		t.Fatalf("startMounts: %v", err)
	}
	defer stop()
	if got := f.askedPrefixed("mount-workload "); len(got) != 0 {
		t.Errorf("asked %v", got)
	}
	if got := f.askedPrefixed("mount-volume "); len(got) != 2 {
		t.Errorf("volumes %v, want both one by one", got)
	}
}

// The projection of a workload whose share is mounted copies nothing: the
// variables naming its files point into the share, and files-of is never
// asked.
func TestProjectWorkloadEnvUsesTheShare(t *testing.T) {
	root := t.TempDir()
	cert := filepath.Join(root, "etc", "tls", "tls.crt")
	if err := os.MkdirAll(filepath.Dir(cert), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cert, []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	setWorkloadShare("geo", &workloadShare{root: root, files: []string{"/etc/tls"}})
	t.Cleanup(func() { setWorkloadShare("geo", nil) })
	t.Setenv("PLUG_TEST_TLS", "")
	t.Setenv("PLUG_TEST_GONE", "")
	f := &fakeExec{replies: map[string]string{
		"env-ofz geo": "PLUG_TEST_TLS=/etc/tls/tls.crt\x00PLUG_TEST_GONE=/etc/tls/absent",
	}}
	said := captureStderr(t)
	projectWorkloadEnv(f, "geo", envPolicy{}, mountPolicy{})
	out := said()
	for _, a := range f.asked {
		if strings.HasPrefix(a, "files-of") {
			t.Errorf("files-of asked beside a share: %v", f.asked)
		}
	}
	if got := os.Getenv("PLUG_TEST_TLS"); got != cert {
		t.Errorf("PLUG_TEST_TLS = %q, want %q", got, cert)
	}
	if got := os.Getenv("PLUG_TEST_GONE"); got != "/etc/tls/absent" {
		t.Errorf("PLUG_TEST_GONE = %q: a file not in the share keeps the pod's path", got)
	}
	if !strings.Contains(out, "served live under "+root) || !strings.Contains(out, "PLUG_TEST_GONE keeps the pod's path") {
		t.Errorf("said %q", out)
	}
}

// --no-mount: "bring nothing of what the workload mounts". What it leaves out
// is at or under its paths, files and volumes alike.
func TestNoMountPolicyLeaves(t *testing.T) {
	all := parseNoMount("")
	if !all.leaves("/etc/tls") || !strings.Contains(all.said("geo"), "nothing it mounts is brought over") {
		t.Error("a bare --no-mount leaves everything out, and says so")
	}
	some := parseNoMount("/etc/app,/data/")
	for p, want := range map[string]bool{"/etc/app": true, "/etc/app/x.yaml": true, "/etc/application": false, "/data/x": true, "/etc/tls": false} {
		if some.leaves(p) != want {
			t.Errorf("leaves(%s) = %v, want %v", p, !want, want)
		}
	}
	if line := some.said("geo"); !strings.Contains(line, "/data/,/etc/app not brought over") {
		t.Errorf("said %q", line)
	}
	if (mountPolicy{}).said("geo") != "" || (mountPolicy{}).leaves("/etc/tls") {
		t.Error("the zero policy brings everything and says nothing")
	}
}

// A bare --no-mount copies nothing either: no files-of, the variables keep
// the pod's paths, and the session says so once.
func TestProjectWorkloadEnvWithNoMountBringsNothing(t *testing.T) {
	t.Setenv("PLUG_TEST_TLS", "")
	f := &fakeExec{replies: map[string]string{"env-ofz geo": "PLUG_TEST_TLS=/etc/tls/tls.crt"}}
	said := captureStderr(t)
	projectWorkloadEnv(f, "geo", envPolicy{}, parseNoMount(""))
	out := said()
	for _, a := range f.asked {
		if strings.HasPrefix(a, "files-of") {
			t.Errorf("files-of asked under --no-mount: %v", f.asked)
		}
	}
	if os.Getenv("PLUG_TEST_TLS") != "/etc/tls/tls.crt" {
		t.Errorf("PLUG_TEST_TLS = %q, want the pod's path", os.Getenv("PLUG_TEST_TLS"))
	}
	if strings.Count(out, "--no-mount: nothing it mounts is brought over") != 1 {
		t.Errorf("said %q", out)
	}
}

// --no-mount=/etc/app with the copy as the fallback: what it leaves out is
// not kept on disk, and the variables naming it keep the pod's path; the rest
// is copied and repointed as before.
func TestProjectWorkloadEnvLeavesOutOfTheCopy(t *testing.T) {
	tmp := sandboxTemp(t)
	t.Setenv("PLUG_TEST_TLS", "")
	t.Setenv("PLUG_TEST_APP", "")
	f := &fakeExec{replies: map[string]string{
		"env-ofz geo": "PLUG_TEST_TLS=/etc/tls/tls.crt\x00PLUG_TEST_APP=/etc/app/app.yaml",
		"files-of geo": filesOfReply(t, []string{"/etc/tls", "/etc/app"},
			tarMember{name: "etc/tls/tls.crt", body: "PEM"}, tarMember{name: "etc/app/app.yaml", body: "mode: one"}),
	}}
	t.Cleanup(removeProjectedFiles)
	said := captureStderr(t)
	projectWorkloadEnv(f, "geo", envPolicy{}, parseNoMount("/etc/app"))
	said()
	if os.Getenv("PLUG_TEST_APP") != "/etc/app/app.yaml" {
		t.Errorf("PLUG_TEST_APP = %q, want the pod's path", os.Getenv("PLUG_TEST_APP"))
	}
	tls := os.Getenv("PLUG_TEST_TLS")
	if !strings.HasPrefix(tls, tmp) || !strings.HasSuffix(tls, filepath.Join("etc", "tls", "tls.crt")) {
		t.Errorf("PLUG_TEST_TLS = %q, want the copy under %s", tls, tmp)
	}
	dir := strings.TrimSuffix(tls, filepath.Join("etc", "tls", "tls.crt"))
	if _, err := os.Stat(filepath.Join(dir, "etc", "app")); !os.IsNotExist(err) {
		t.Errorf("the left-out files stayed on disk (%v)", err)
	}
	if got := projectedFilesOf("geo").paths; !reflect.DeepEqual(got, []string{"/etc/tls"}) {
		t.Errorf("recorded %v, want /etc/tls alone", got)
	}
}

// An argument naming a left-out path keeps it, even inside a mount that was
// brought.
func TestRepointSessionArgsHoldsBackWhatNoMountLeftOut(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"tls.crt", "tls.key"} {
		p := filepath.Join(root, "etc", "tls", f)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	recordLiveFiles("geo", root, []string{"/etc/tls"})
	t.Cleanup(removeProjectedFiles)
	cfg := config{exposes: exposeSpecs("geo:80:3000"), mountPolicy: parseNoMount("/etc/tls/tls.key")}
	said := captureStderr(t)
	got := repointSessionArgs(cfg, []string{"--cert=/etc/tls/tls.crt", "--key=/etc/tls/tls.key"})
	said()
	if want := []string{"--cert=" + filepath.Join(root, "etc", "tls", "tls.crt"), "--key=/etc/tls/tls.key"}; !reflect.DeepEqual(got, want) {
		t.Errorf("args %v, want %v", got, want)
	}
}
