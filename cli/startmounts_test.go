package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// startMounts is the client side of the live mount: what it asks the agent,
// what it records on this machine, what the projection sees and what the
// teardown undoes. Driven here over the in-memory transport, with the OS's
// SMB client stood in by a fake, since nothing in these is about SMB.

// mountAgent answers like an agent that serves any volume asked of it and has
// no share to start.
func mountAgent(cmd string) (string, error) {
	switch {
	case strings.HasPrefix(cmd, "mount-volume "):
		f := strings.Fields(cmd)
		return "mounted host=plug-mnt-" + strings.Trim(f[2], "/") + " port=445 share=vol user=plug", nil
	case strings.HasPrefix(cmd, "mount-status "):
		return "status running", nil
	case strings.HasPrefix(cmd, "unmount-volume "):
		return "ok", nil
	case strings.HasPrefix(cmd, "mount-workload "):
		// No share to start here: these tests are about the volumes taken
		// one by one.
		return "error: unsupported: this agent has no orchestrator access, so it has no share to start", nil
	}
	return "error: unknown command", nil
}

// fakeSMB stands in for the OS's SMB client: it records every mount and
// unmount and answers a path of its own on Windows, where the real one picks
// a drive letter.
type fakeSMB struct {
	// mu: a session mounts again on its own after a reconnect, while the test
	// that cut it is reading.
	mu        sync.Mutex
	mounted   []mountTarget
	at        []string
	unmounted []string
	err       error
	// failFirst mounts are refused before one holds, the way a name the
	// machine does not find yet is.
	failFirst int
	// letGo: the system no longer holds what was mounted (mountHeld), until
	// something is mounted again.
	letGo bool
}

// seen is what was mounted and unmounted so far, copies.
func (s *fakeSMB) seen() (mounted []mountTarget, at, unmounted []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]mountTarget{}, s.mounted...), append([]string{}, s.at...), append([]string{}, s.unmounted...)
}

func installFakeSMB(t *testing.T) *fakeSMB {
	t.Helper()
	savedMount, savedUnmount, savedHeld := mountSMB, unmountSMB, mountHeld
	t.Cleanup(func() { mountSMB, unmountSMB, mountHeld = savedMount, savedUnmount, savedHeld })
	s := &fakeSMB{}
	mountHeld = func(string) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.letGo
	}
	mountSMB = func(target mountTarget, path string) (string, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.err != nil {
			return "", s.err
		}
		if s.failFirst > 0 {
			s.failFirst--
			return "", errors.New("System error 67 has occurred. The network name cannot be found.")
		}
		if path == "" {
			path = string(rune('Z'-len(s.at))) + `:\`
		}
		s.mounted = append(s.mounted, target)
		s.at = append(s.at, path)
		s.letGo = false
		return path, nil
	}
	unmountSMB = func(path string) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.unmounted = append(s.unmounted, path)
		return nil
	}
	return s
}

// fakeMountSession is a fakeSession whose cluster dials answer at once, the way
// a helper that is up does.
// geoMounts are explicit mounts of geo's volumes, each at a directory of the
// test's own: what the per-volume path (mountOne) is driven with.
func geoMounts(t *testing.T, volumes ...string) []mountSpec {
	t.Helper()
	dir := t.TempDir()
	var out []mountSpec
	for _, v := range volumes {
		out = append(out, mountSpec{name: "geo", volume: v, path: filepath.Join(dir, filepath.FromSlash(v))})
	}
	return out
}

func fakeMountSession(reply func(string) (string, error)) *fakeSession {
	f := newFakeSession(reply)
	f.dial = func(string) (net.Conn, error) {
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	return f
}

var hexPass = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Each --mount gets its own helper, labelled with the session's liveness port
// and a credential minted here, is mounted where it was asked and recorded as
// the person's; the teardown undoes them, last mounted first.
func TestStartMountsMountsEachExplicitMount(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	smb := installFakeSMB(t)
	f := fakeMountSession(mountAgent)
	installFakeSession(t, f)
	mounts := geoMounts(t, "/data", "/logs")
	cfg := config{host: "agent.example", port: "2222", mounts: mounts}

	stop, err := startMountsAlone(cfg)
	if err != nil {
		t.Fatalf("startMounts: %v", err)
	}
	asked := f.askedPrefixed("mount-volume ")
	if len(asked) != 2 {
		t.Fatalf("mount-volume asked %d time(s), want one per volume: %v", len(asked), f.verbs())
	}
	for i, want := range []string{"mount-volume geo /data 40001 ", "mount-volume geo /logs 40001 "} {
		if !strings.HasPrefix(asked[i], want) || !hexPass.MatchString(strings.TrimPrefix(asked[i], want)) {
			t.Errorf("verb %q, want %q followed by the session's hex credential", asked[i], want)
		}
	}
	if len(smb.mounted) != 2 || smb.mounted[0].host != "plug-mnt-data" || smb.mounted[0].share != "vol" || !hexPass.MatchString(smb.mounted[0].pass) {
		t.Errorf("mounted %+v, want the helper the agent named, with the minted credential", smb.mounted)
	}
	if runtime.GOOS != "windows" && (smb.at[0] != mounts[0].path || smb.at[1] != mounts[1].path) {
		t.Errorf("mounted at %v, want where each was asked", smb.at)
	}
	// The forward the OS client dials is this process's own loopback listener
	// where the OS needs one.
	if mountUsesForward() && !strings.HasPrefix(smb.mounted[0].local, "127.0.0.1:") {
		t.Errorf("the mount was pointed at %q, want a loopback forward", smb.mounted[0].local)
	}
	// The record a crash would leave.
	recs := mountRecords()
	if len(recs) != 2 {
		t.Fatalf("records = %+v, want one per mount", recs)
	}
	for _, r := range recs {
		if r.pid != os.Getpid() || r.cluster != "agent.example:2222" || r.auto {
			t.Errorf("record %+v, want this pid, the cluster and not automatic", r)
		}
	}

	stop()
	if len(smb.unmounted) != 2 || smb.unmounted[0] != smb.at[1] || smb.unmounted[1] != smb.at[0] {
		t.Errorf("unmounted %v, want both, last mounted first", smb.unmounted)
	}
	if got := f.askedPrefixed("unmount-volume "); len(got) != 2 || got[0] != "unmount-volume geo /logs 40001" {
		t.Errorf("helpers released as %v", got)
	}
	if recs := mountRecords(); len(recs) != 0 {
		t.Errorf("records survived the teardown: %+v", recs)
	}
	// The connection is the run's, which goes on using it: the mounts let go
	// of what they held on it, the liveness forward, and nothing else.
	if got := f.released(); len(got) != 1 || got[0] != 1 {
		t.Errorf("the liveness forward was let go of %v time(s), want once", got)
	}
	if f.closedTimes() != 0 {
		t.Errorf("the mounts closed the run's connection (%d time(s))", f.closedTimes())
	}
}

// An explicit --mount beside a takeover goes exactly where it was asked and is
// not recorded as automatic; --no-mount alone mounts nothing and dials nothing.
func TestStartMountsHonoursThePolicyAndTheExplicitMounts(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	smb := installFakeSMB(t)
	f := fakeMountSession(mountAgent)
	installFakeSession(t, f)
	at := filepath.Join(t.TempDir(), "srv", "data")
	cfg := config{host: "agent.example", port: "2222", exposes: exposeSpecs("geo:80:3000"),
		mountPolicy: parseNoMount("/logs"),
		mounts:      []mountSpec{{name: "geo", volume: "data", path: at}}}

	stop, err := startMountsAlone(cfg)
	if err != nil {
		t.Fatalf("startMounts: %v", err)
	}
	defer stop()
	if got := f.askedPrefixed("mount-volume "); len(got) != 1 || !strings.HasPrefix(got[0], "mount-volume geo data ") {
		t.Errorf("asked %v, want the explicit mount alone", got)
	}
	if runtime.GOOS != "windows" && (len(smb.at) != 1 || smb.at[0] != at) {
		t.Errorf("the explicit mount landed at %v, want %s", smb.at, at)
	}
	auto := 0
	for _, r := range mountRecords() {
		if r.auto {
			auto++
		}
	}
	if auto != 0 {
		t.Errorf("%d automatic record(s), want none: the explicit mount is the person's", auto)
	}

	// Off entirely: nothing to do, nothing dialled.
	g := fakeMountSession(mountAgent)
	installFakeSession(t, g)
	off, err := startMountsAlone(config{exposes: exposeSpecs("geo:80:3000"), mountPolicy: parseNoMount("")})
	if err != nil {
		t.Fatal(err)
	}
	off()
	if len(g.verbs()) != 0 {
		t.Errorf("--no-mount still asked the agent: %v", g.verbs())
	}
}

// A workload with nothing to serve, or an agent with no share to start, mounts
// nothing and keeps nothing armed for it on the run's connection, which it
// leaves open.
func TestStartMountsWithNothingToMount(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	installFakeSMB(t)
	for _, reply := range []string{"none", "error: unsupported: this agent has no orchestrator access"} {
		f := fakeMountSession(func(cmd string) (string, error) {
			if strings.HasPrefix(cmd, "mount-workload geo ") {
				return reply, nil
			}
			return mountAgent(cmd)
		})
		installFakeSession(t, f)
		stop, err := startMountsAlone(config{exposes: exposeSpecs("geo:80:3000")})
		if err != nil {
			t.Fatalf("%q: %v", reply, err)
		}
		stop()
		if got := f.askedPrefixed("mount-volume "); len(got) != 0 {
			t.Errorf("%q: mounted %v", reply, got)
		}
		if got := f.released(); len(got) != 1 || got[0] != 1 {
			t.Errorf("%q: the liveness forward was let go of %v time(s), want once", reply, got)
		}
		if f.closedTimes() != 0 {
			t.Errorf("%q: the run's connection was closed (%d time(s)) for a workload that mounts nothing", reply, f.closedTimes())
		}
	}
}

// A mount that fails ends the session, and what was mounted before it is
// unmounted, its helper released and its record forgotten. The progress line
// of the failed one is closed with the failure, including when it is the
// local forward that could not be opened: that one used to be left spinning.
func TestStartMountsUndoesEverythingWhenOneMountFails(t *testing.T) {
	for _, c := range []struct {
		name    string
		bind    string
		smbErr  string
		wantErr string
	}{
		{"the OS refuses the mount", "127.0.0.1:0", "mount_smbfs: Authentication error", "Authentication error"},
		{"the forward cannot listen", "127.0.0.1:99999", "", "cannot listen"},
	} {
		if c.bind != "127.0.0.1:0" && !mountUsesForward() {
			continue // no forward on this OS outside --dockerrun
		}
		sandboxHome(t)
		sandboxTemp(t)
		smb := installFakeSMB(t)
		savedBind := mountForwardBind
		t.Cleanup(func() { mountForwardBind = savedBind })
		f := fakeMountSession(mountAgent)
		installFakeSession(t, f)
		// The first volume mounts; the second fails.
		mounts := 0
		realMount := mountSMB
		mountSMB = func(target mountTarget, path string) (string, error) {
			mounts++
			if mounts == 2 && c.smbErr != "" {
				return "", errStr(c.smbErr)
			}
			return realMount(target, path)
		}
		specs := geoMounts(t, "/data", "/logs")
		if c.bind != "127.0.0.1:0" {
			specs = specs[:1]
			mountForwardBind = c.bind
		}
		lines := captureStderr(t)
		_, err := startMountsAlone(config{host: "agent.example", port: "2222", mounts: specs})
		out := lines()
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.wantErr)
		}
		if !strings.Contains(out, ": failed (") {
			t.Errorf("%s: the progress line was never closed with the failure:\n%s", c.name, out)
		}
		if len(smb.unmounted) != len(smb.at) {
			t.Errorf("%s: mounted at %v, unmounted %v", c.name, smb.at, smb.unmounted)
		}
		if recs := mountRecords(); len(recs) != 0 {
			t.Errorf("%s: records left by the failed session: %+v", c.name, recs)
		}
		if got := f.released(); len(got) != 1 || got[0] != 1 {
			t.Errorf("%s: the liveness forward was let go of %v time(s), want once", c.name, got)
		}
		if f.closedTimes() != 0 {
			t.Errorf("%s: a failed mount closed the run's connection (%d time(s))", c.name, f.closedTimes())
		}
	}
}

type errStr string

func (e errStr) Error() string { return string(e) }

// One record per mountpoint means one NAME per path. The name is the path in
// hex, cut to fit a file name, and the automatic mounts of one workload share
// a session-directory prefix that on macOS is longer than the cut: two
// volumes used to write the same record, and the sweep after a crash saw one.
func TestMountRecordNamesStayDistinctUnderALongSharedPrefix(t *testing.T) {
	prefix := strings.Repeat("plug-vol-session", 5) // past the cut on its own
	a := recordName(filepath.Join(prefix, "data"))
	b := recordName(filepath.Join(prefix, "logs"))
	if a == b {
		t.Fatalf("two mountpoints under one long prefix share a record name: %s", a)
	}
	if len(a) > 120 || len(b) > 120 {
		t.Errorf("record names are %d and %d long, want at most 120", len(a), len(b))
	}
	// A short path is still just its hex: what doctor and a person see.
	if short := recordName(filepath.Join(string(filepath.Separator), "data")); len(short) > 120 || short != recordName(filepath.Join(string(filepath.Separator), "data")) {
		t.Errorf("a short path's record name is not stable: %s", short)
	}
}

// A reconnect while a helper starts moves the session's liveness port, and a
// helper left under the old one is a dead session's to the agent's sweep. The
// helper being started is asked for again under the new port before it is
// mounted; one mounted earlier, under the old port, is caught up as soon as the
// re-provisioner is armed, which asks for every helper again as after any
// reconnect. Either way every mount ends under the current port.
func TestStartMountsReprovisionsAHelperWhoseSessionPortMoved(t *testing.T) {
	for _, tc := range []struct {
		name   string
		flipAt int // the cluster dial (one per helper answering) during which the session reconnects
		want   []string
	}{
		{"while the first helper starts", 1, []string{"mount-volume geo /data 40001 ", "mount-volume geo /data 40077 ", "mount-volume geo /logs 40077 "}},
		{"while the second helper starts", 2, []string{"mount-volume geo /data 40001 ", "mount-volume geo /logs 40001 ", "mount-volume geo /logs 40077 ",
			"mount-volume geo /data 40077 ", "mount-volume geo /logs 40077 "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sandboxHome(t)
			sandboxTemp(t)
			installFakeSMB(t)
			f := fakeMountSession(mountAgent)
			dials := 0
			f.dial = func(string) (net.Conn, error) {
				f.mu.Lock()
				dials++
				if dials == tc.flipAt {
					e := f.exposed[0]
					e.mu.Lock()
					e.port = "40077"
					e.mu.Unlock()
				}
				f.mu.Unlock()
				a, b := net.Pipe()
				b.Close()
				return a, nil
			}
			installFakeSession(t, f)
			stop, err := startMountsAlone(config{host: "agent.example", port: "2222", mounts: geoMounts(t, "/data", "/logs")})
			if err != nil {
				t.Fatalf("startMounts: %v", err)
			}
			defer stop()
			deadline := time.Now().Add(5 * time.Second)
			var asked []string
			for {
				asked = f.askedPrefixed("mount-volume ")
				if len(asked) >= len(tc.want) || time.Now().After(deadline) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if len(asked) != len(tc.want) {
				t.Fatalf("mount-volume asked as %q, want %q", asked, tc.want)
			}
			for i, want := range tc.want {
				if !strings.HasPrefix(asked[i], want) {
					t.Errorf("verb %d = %q, want %q...", i, asked[i], want)
				}
			}
		})
	}
}

// A helper that refused the agent: the SMB client says "timed out", and the
// error says what the helper saw instead, with the address to let in. Would
// have caught: a refused mount reported as an opaque SMB timeout, its cause
// in the log of a pod deleted with the session.
func TestAMountRefusedByTheHelperSaysWhatToAllow(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	smb := installFakeSMB(t)
	smb.err = errStr("server connection failed: Operation timed out")
	f := fakeMountSession(func(cmd string) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "mount-status "):
			return "status refused: 10.1.0.8, while only 10.0.0.5 may connect", nil
		}
		return mountAgent(cmd)
	})
	installFakeSession(t, f)
	_, err := startMountsAlone(config{host: "agent.example", port: "2222", mounts: geoMounts(t, "/data")})
	if err == nil {
		t.Fatal("the mount succeeded")
	}
	for _, want := range []string{"Operation timed out", "came from 10.1.0.8", "PLUG_MOUNT_ALLOW=10.1.0.8"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q in it", err, want)
		}
	}
	if refusalHint("running") != "" || refusalHint("pending: Unschedulable") != "" {
		t.Error("a hint for a helper that refused nothing")
	}
}

// Under --dockerrun the workload's share is asked for and served for the
// container, not mounted here; a path the user's own line mounts (-v
// ./data:/data) is the user's, so docker is not handed two mounts at one path,
// which it refuses. The teardown gives the share back.
func TestADockerRunIsServedTheShareLessWhatItsLineMounts(t *testing.T) {
	sandboxHome(t)
	sandboxTemp(t)
	smb := installFakeSMB(t)
	f := fakeMountSession(shareAgent)
	installFakeSession(t, f)
	saved := dockerShares
	t.Cleanup(func() { dockerShares = saved })
	cfg := config{host: "agent.example", port: "2222", envPolicy: envPolicy{from: "geo"},
		dockerRun: true, dockerTargets: []string{"/data"}}

	stop, err := startMountsAlone(cfg)
	if err != nil {
		t.Fatalf("startMounts: %v", err)
	}
	if got := f.askedPrefixed("mount-workload geo "); len(got) != 1 {
		t.Errorf("asked %v, want the share once", f.verbs())
	}
	if got := f.askedPrefixed("mount-volume "); len(got) != 0 {
		t.Errorf("volumes asked one by one: %v", got)
	}
	if len(smb.at) != 0 {
		t.Errorf("mounted on this host at %v, want nothing", smb.at)
	}
	if len(dockerShares) != 1 {
		t.Fatalf("shares for the container: %+v", dockerShares)
	}
	sh := dockerShares[0]
	if sh.name != "geo" || !reflect.DeepEqual(sh.files, []string{"/etc/tls"}) || !reflect.DeepEqual(sh.volumes, []string{"/logs"}) ||
		!strings.HasPrefix(sh.target.local, "127.0.0.1:") || sh.target.share != "vol" || !hexPass.MatchString(sh.target.pass) {
		t.Errorf("share %+v, want /etc/tls and /logs through a loopback forward: /data is mounted by the line", sh)
	}
	stop()
	if got := f.askedPrefixed("unmount-volume geo " + workloadShareVolume + " "); len(got) != 1 {
		t.Errorf("the share was not given back: %v", f.verbs())
	}
}
