package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// A workload's SHARE, on Kubernetes: everything the workload mounts that plug
// hands over, its Secret and ConfigMap files and its data volumes, served live
// by one clone of it for the session (agent/mountworkload.go) and mounted here
// ONCE, at a session directory R, so a cluster path P is R/P.
//
// The files used to be copied once at session start (files-of), and went
// stale: the kubelet updates a mounted Secret or ConfigMap in a running pod and
// renews a projected service account token, and the copy kept the first one.
// They also sat in clear in a temp directory. Served from the clone they are
// what the workload has, as it changes, read-only, and nothing of them is
// written here.
//
// Same layout as before, so the same repointing: the variables and arguments
// that name a file go to R/P when the file is there (localizeFileEnv,
// repointArgs), those that name a volume path go to R/P (localizeVolumeEnv).
// One mount, recorded and torn down like any other (markMounted, stop,
// sweepOrphanMounts, doctor), under the volume token workloadShareVolume so
// the existing verbs (mount-status, unmount-volume) and the re-provisioner
// treat it as one more mount.
//
// It is asked for first, for every workload whose volumes are mounted by
// default. A workload with nothing to serve mounts nothing; a share the
// agent or this machine could not mount ends the session with the reason,
// and nothing is copied in its place. Under --dockerrun nothing is mounted on
// this host: the container is given the share as a cifs volume, each path of
// it at its cluster path (dockerMountFlags).

// workloadShareVolume is the token the agent knows the share by where a
// volume would be named (agent/mountworkload.go, mountWorkloadVolume).
const workloadShareVolume = "_workload"

var (
	errShareUnsupported = errors.New("the agent serves volumes one by one here")
	errShareNone        = errors.New("the workload has nothing to serve")
)

// workloadShare is a workload's share as this session mounted it: where it is,
// and the cluster paths of the files and volumes under it.
type workloadShare struct {
	root           string
	files, volumes []string
}

var workloadShares = struct {
	sync.Mutex
	by map[string]workloadShare
}{by: map[string]workloadShare{}}

// workloadShareOf is the share mounted for name, if any: the projection reads
// it to repoint the variables.
func workloadShareOf(name string) (workloadShare, bool) {
	workloadShares.Lock()
	defer workloadShares.Unlock()
	sh, ok := workloadShares.by[name]
	return sh, ok
}

func setWorkloadShare(name string, sh *workloadShare) {
	workloadShares.Lock()
	defer workloadShares.Unlock()
	if sh == nil {
		delete(workloadShares.by, name)
		return
	}
	workloadShares.by[name] = *sh
}

// parseShareReply reads what mount-workload answered: "# " notes, then the
// mounted line (parseMountReply), "none", or an error. The three answers that
// are not a share come back as the errors the caller falls back on.
func parseShareReply(out string) (mountReply, []string, error) {
	var notes []string
	last := ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimRight(line, "\r")
		if n, ok := strings.CutPrefix(line, "# "); ok {
			notes = append(notes, n)
			continue
		}
		if strings.TrimSpace(line) != "" {
			last = strings.TrimSpace(line)
		}
	}
	switch {
	case strings.HasPrefix(last, "error: unsupported:"):
		return mountReply{}, notes, errShareUnsupported
	case last == "none":
		return mountReply{}, notes, errShareNone
	}
	r, err := parseMountReply(last)
	if err == nil && len(r.files) == 0 && len(r.volumes) == 0 {
		return mountReply{}, notes, errShareNone
	}
	return r, notes, err
}

// provisionShare asks the agent for the workload's share under the session's
// current liveness port.
func provisionShare(tr sessionTransport, m *liveMount, agentPort string) (mountReply, []string, error) {
	// The workload's stand-in serves them itself: nothing to start.
	if st := standinOf(m.spec.name); st != nil {
		r, err := st.shareReply()
		return r, nil, err
	}
	cmd := "mount-workload " + m.spec.name + " " + agentPort + " " + m.pass
	if m.leaveOut != "" {
		cmd += " " + m.leaveOut
	}
	// All of the answer: the notes come before the line that matters.
	out, err := tr.ExecAll(cmd)
	if err != nil {
		return mountReply{}, nil, fmt.Errorf("asking the agent for %s's share: %w", m.spec.name, err)
	}
	return parseShareReply(out)
}

// leaveOutArg is the verb's last argument: the paths --no-mount=/a,/b named,
// sorted, comma-separated; "" when none.
func leaveOutArg(p mountPolicy) string {
	var out []string
	for v := range p.drop {
		out = append(out, v)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// shareVerbWait is how long the agent may take to answer mount-workload before
// the session shows a progress line: an agent that does not serve shares
// answers at once, and a line for it would be noise.
var shareVerbWait = time.Second

// shareWorkload mounts name's share under dir and records it. False without
// s.refused means there is nothing to serve (a workload that mounts nothing,
// an agent with no orchestrator to start a share on). A share that cannot be
// had is replaced by nothing: the
// share is the only way a workload's files reach the process. s.refused says why and
// the session ends before it takes anything over, whatever the agent started
// released.
func (s *mountSession) shareWorkload(name, dir string) bool {
	m := &liveMount{
		spec:     mountSpec{name: name, volume: workloadShareVolume, path: autoMountPath(dir, "/"+name), auto: true},
		pass:     mintMountPass(),
		leaveOut: leaveOutArg(s.cfg.mountPolicy),
	}
	if m.pass == "" {
		s.refused = fmt.Errorf("%s: its files and volumes could not be served live: no entropy to mint the mount credential", name)
		return false
	}
	st := standinOf(name)
	if st != nil {
		// Its file server runs with the run's credential, and it is let go of
		// when the cluster takes the workload back: a share of its own then
		// takes over under the same credential, behind the same mount.
		m.pass = st.id.pass
		st.whenLost(s.rearm)
	}
	type answer struct {
		reply mountReply
		notes []string
		err   error
	}
	port := s.live.AgentPort()
	ch := make(chan answer, 1)
	go func() {
		r, notes, err := provisionShare(s.tr, m, port)
		ch <- answer{r, notes, err}
	}()
	var p *progress
	var a answer
	select {
	case a = <-ch:
	case <-time.After(shareVerbWait):
		p = startProgress("serving " + name + "'s files and volumes live")
		p.step("the agent is starting its clone")
		a = <-ch
	}
	for _, n := range a.notes {
		info("%s: %s", name, n)
	}
	nothing := func() bool {
		if p != nil {
			p.done("nothing to serve")
		}
		return false
	}
	failed := func(why string) bool {
		if p != nil {
			p.done("failed")
		}
		if !mountedAt(m.spec.path) {
			_ = os.RemoveAll(dir) // empty once nothing is mounted under it
		}
		s.refused = fmt.Errorf("%s: its files and volumes could not be served live: %s", name, why)
		return false
	}
	switch {
	case errors.Is(a.err, errShareUnsupported), errors.Is(a.err, errShareNone):
		return nothing()
	case a.err != nil:
		// The agent may have started it before it failed: released, so the
		// sweep does not have to.
		s.release(m, port)
		return failed("its share could not be started (" + a.err.Error() + ")")
	}
	if p == nil {
		p = startProgress("serving " + name + "'s files and volumes live")
	}
	m.agentPort = port
	reply := a.reply
	pinMountName(s.cfg, reply.host)
	target := net.JoinHostPort(reply.host, reply.port)
	if st == nil {
		p.step("clone " + reply.host + " starting")
	}
	if err := mountHelperReady(s.tr, target, mountHelperBudget, func() string { return helperStatus(s.tr, m, port) }, p); err != nil {
		s.release(m, port)
		return failed("its share did not answer (" + err.Error() + ")")
	}
	p.step("mounting")
	t := mountTarget{mountReply: reply, pass: m.pass}
	if mountUsesForward() || s.cfg.dockerRun {
		fw, err := newMountForward(mountForwardBind, target, s.tr.DialCluster)
		if err != nil {
			s.release(m, port)
			return failed("its share could not be forwarded (" + err.Error() + ")")
		}
		m.fw = fw
		t.local = fw.Addr()
	}
	if s.cfg.dockerRun {
		// Not mounted here: handed to the container as one cifs volume the
		// daemon mounts through the forward, each path of it at its cluster
		// path (dockerMountFlags). What the user's own line mounts there is
		// the user's.
		keep := func(paths []string) []string {
			var out []string
			for _, p := range paths {
				if mountedByUser(p, s.cfg.dockerTargets) {
					info("%s: %s is mounted by your `docker run` line, which the container gets instead of the workload's", name, p)
					continue
				}
				out = append(out, p)
			}
			return out
		}
		files, volumes := keep(reply.files), keep(reply.volumes)
		s.mounts = append(s.mounts, m)
		a2 := autoMounts[name]
		a2.dir = dir
		autoMounts[name] = a2
		dockerShares = append(dockerShares, dockerShare{name: name, target: t, files: files, volumes: volumes})
		p.done(fmt.Sprintf("served for the container through %s: %d file mount(s) read-only and %d volume(s) read-write, live", t.local, len(files), len(volumes)))
		return true
	}
	at, err := mountSMB(t, m.spec.path)
	if err != nil {
		if m.fw != nil {
			m.fw.Close()
		}
		s.release(m, port)
		if errors.Is(err, errNetworkVolumes) {
			p.done("refused by macOS")
			if !mountedAt(m.spec.path) {
				_ = os.RemoveAll(dir) // empty once nothing is mounted under it
			}
			s.refused = err
			return false
		}
		return failed("its share could not be mounted here (" + err.Error() + ")")
	}
	m.spec.path = at
	m.mounted = true
	m.host = reply.host
	m.unmark = markMounted(m.spec, t.local, net.JoinHostPort(s.cfg.host, s.cfg.port))
	s.mounts = append(s.mounts, m)
	sh := workloadShare{root: at, files: reply.files, volumes: reply.volumes}
	setWorkloadShare(name, &sh)
	a2 := autoMounts[name]
	a2.dir = dir
	for _, v := range reply.volumes {
		a2.mounts = append(a2.mounts, volumeMount{cluster: v, local: filepath.Join(at, filepath.FromSlash(v))})
	}
	autoMounts[name] = a2
	p.done(fmt.Sprintf("mounted at %s: %d file mount(s) read-only and %d volume(s) read-write, live", at, len(reply.files), len(reply.volumes)))
	return true
}

// release gives a share the session will not use back to the agent.
func (s *mountSession) release(m *liveMount, port string) {
	if standinOf(m.spec.name) != nil {
		return // served by the stand-in, which goes with the name
	}
	_, _ = s.tr.Exec("unmount-volume " + m.spec.name + " " + workloadShareVolume + " " + port)
}
