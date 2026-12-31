package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/softwarity/plug/cli/internal/tunnel"
)

// The live mount (--mount): a workload's volume - a Docker volume, a bind, a
// PVC - at a path on this machine, read AND written by the command, for the
// length of the session. Every mode: -s (the parked workload's volume), -c
// --env-of (another workload's), and the same wire format across the exec.
//
// Nothing is installed here. The agent starts a helper beside the workload
// that serves the volume over SMB (agent/mount.go); this side opens a local
// forward to it through the tunnel - what plug does for every service - and
// mounts it with the SMB client the OS ships with: mount_smbfs on macOS, the
// cifs module on Linux (mount(2), no cifs-utils), the redirector on Windows.
// The OS's client reconnects on its own, so a tunnel blip is a pause, not a
// broken mount; a reconnect re-provisions the helper (its label is immutable,
// like a signpost's) with the SAME credential, minted here, so the client's
// reconnection authenticates.
//
// What a crash leaves behind is recorded (~/.plug/mounts) the way served
// names are, so the next run and `plug doctor` can unmount it, and the agent's
// sweep reaps the helper whose session no longer answers.

// By DEFAULT every data volume of the workload is mounted, without being
// named, with its secret and config files, as ONE share (mountshare.go): a
// takeover (-s) and --env-of ask the agent for it and mount it under the
// session's temp directory, each volume at its cluster path under it, then
// repoint the variables that name that path - the same
// "option B" the mounted secret files take, and for the same reason: the
// exact path is not always creatable here (macOS seals its root, Linux plug
// is not root). The process finds its data where its environment names it,
// and knows nothing. --no-mount brings nothing the workload mounts (no
// volume, and no file either, served or copied), --no-mount=/a,/b leaves
// those paths out; --mount is the explicit form, at the exact path, for the process that
// hard-codes one.
//
// mountSpec is one --mount: the workload, what to mount of it, and where.
//
//	--mount /data                  the workload's /data, at /data here
//	--mount data:/srv/data         its volume `data`, at /srv/data here
//	--mount /data:/srv/data        its /data, at /srv/data here
//	--mount api:data:/srv/data     the volume `data` of `api` (explicit)
//
// The workload is implied when unnamed: the one -s name, or --env-of.
type mountSpec struct {
	name   string // workload name; "" until resolved against -s / --env-of
	volume string // volume/PVC name, or the absolute path it has in the workload
	path   string // absolute path on this machine ("" for an automatic one the OS places itself)
	auto   bool   // mounted by default, not asked for: reported to the projection
}

func (m mountSpec) String() string { return m.name + ":" + m.volume + ":" + m.path }

// mountPolicy is what --no-mount said: "bring nothing of what the workload
// mounts" (off), or nothing at or under these cluster paths (drop), files and
// volumes alike. What is left out is neither served, nor mounted, nor copied:
// the variables and arguments naming it keep the pod's paths, for the
// developer to provide. The zero value brings everything.
type mountPolicy struct {
	off  bool
	drop map[string]bool
}

// leaves says whether the cluster path p is left out: everything is, under a
// bare --no-mount; otherwise p is one of the listed paths or under one.
func (m mountPolicy) leaves(p string) bool {
	if m.off {
		return true
	}
	for d := range m.drop {
		d = strings.TrimRight(d, "/")
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// said is the one line a session prints for name when --no-mount left
// something out, "" when it did not.
func (m mountPolicy) said(name string) string {
	switch {
	case m.off:
		return name + ": --no-mount: nothing it mounts is brought over; variables and arguments naming its files and volumes keep the pod's paths"
	case len(m.drop) > 0:
		return name + ": --no-mount: " + leaveOutArg(m) + " not brought over; variables and arguments naming them keep the pod's paths"
	}
	return ""
}

func parseNoMount(list string) mountPolicy {
	if list == "" {
		return mountPolicy{off: true}
	}
	p := mountPolicy{drop: map[string]bool{}}
	for _, v := range strings.Split(list, ",") {
		if v = strings.TrimSpace(v); v != "" {
			p.drop[filepath.ToSlash(v)] = true
		}
	}
	return p
}

// looksLikePathList tells "/a,/b" (a --no-mount value) from the command that
// follows the bare flag: absolute paths, commas, nothing else.
func looksLikePathList(s string) bool {
	if s == "" {
		return false
	}
	for _, v := range strings.Split(s, ",") {
		if !strings.HasPrefix(v, "/") {
			return false
		}
	}
	return true
}

// volumeMount is one automatic mount as the projection sees it: the cluster
// path, and where it is here. Under the session directory at the same path
// on macOS and Linux; a drive letter on Windows, where a directory cannot
// point at a share without a privilege.
type volumeMount struct {
	cluster, local string
}

// autoMounts is what the automatic mounts did for each workload, read by the
// environment projection to repoint the variables naming a volume path, and
// the session directory they sit under (option B).
var autoMounts = map[string]struct {
	dir    string
	mounts []volumeMount
}{}

// autoMountsFor is the projection's view, or nothing when the workload had
// no volume mounted.
func autoMountsFor(name string) []volumeMount {
	return autoMounts[name].mounts
}

// dockerMount is one mount made for a --dockerrun: nothing is mounted on
// this host - Docker Desktop cannot bind a network mount into its VM, it
// hangs on it - so the CONTAINER gets a docker volume of type cifs that the
// daemon's own kernel mounts, through the forward this process keeps open
// (host.docker.internal on Desktop, the host itself on Linux).
type dockerMount struct {
	spec   mountSpec
	target mountTarget
}

// dockerShare is a workload's share served for a --dockerrun: one cifs volume
// for the container, of which each file mount (read-only) and each data volume
// (read-write) is mounted at its own cluster path.
type dockerShare struct {
	name    string
	target  mountTarget
	files   []string
	volumes []string
}

// dockerShares is what startMounts collected for the --dockerrun in progress,
// read by dockerMountFlags.
var dockerShares []dockerShare

// dockerMounts is what startMounts collected for the --dockerrun in progress,
// read by dockerMountFlags.
var dockerMounts []dockerMount

// localizeVolumeEnv repoints the variables whose value names a mounted
// cluster path (or something under it) at the mount. The longest cluster
// path wins, so /data/logs mounted apart from /data goes to its own mount.
func localizeVolumeEnv(vars []string, mounts []volumeMount) []string {
	if len(mounts) == 0 {
		return vars
	}
	out := make([]string, len(vars))
	for i, kv := range vars {
		out[i] = kv
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(v, "/") {
			continue
		}
		best := volumeMount{}
		for _, m := range mounts {
			if (v == m.cluster || strings.HasPrefix(v, m.cluster+"/")) && len(m.cluster) > len(best.cluster) {
				best = m
			}
		}
		if best.cluster == "" {
			continue
		}
		rest := strings.TrimPrefix(v, best.cluster)
		out[i] = k + "=" + filepath.Join(best.local, filepath.FromSlash(rest))
	}
	return out
}

// winDrivePath catches a trailing Windows path (C:\data) before the colon
// split, since its drive letter carries the very separator the grammar uses.
var winDrivePath = regexp.MustCompile(`^(.*?):([A-Za-z]:(?:[\\/].*)?)$`)

func parseMount(raw string) (mountSpec, error) {
	if raw == "" {
		return mountSpec{}, errors.New("--mount needs a value: [<name>:]<volume-or-path>[:<local-path>]")
	}
	var fields []string
	if m := winDrivePath.FindStringSubmatch(raw); m != nil {
		fields = append(strings.Split(m[1], ":"), m[2])
	} else {
		fields = strings.Split(raw, ":")
	}
	var spec mountSpec
	switch len(fields) {
	case 1:
		spec.volume, spec.path = fields[0], fields[0]
		if !isAbsPath(spec.volume) {
			return mountSpec{}, fmt.Errorf("--mount %s: a volume NAME needs the local path to mount it at (--mount %s:<local-path>); a PATH alone is mounted at the same path here", raw, raw)
		}
	case 2:
		spec.volume, spec.path = fields[0], fields[1]
	case 3:
		spec.name, spec.volume, spec.path = fields[0], fields[1], fields[2]
		if !dnsLabel(spec.name) {
			return mountSpec{}, fmt.Errorf("--mount %s: %q is not a valid service name", raw, spec.name)
		}
	default:
		return mountSpec{}, fmt.Errorf("--mount %s: too many fields ([<name>:]<volume-or-path>[:<local-path>])", raw)
	}
	if spec.volume == "" || strings.ContainsAny(spec.volume, " \t") || strings.Contains(spec.volume, "..") {
		return mountSpec{}, fmt.Errorf("--mount %s: %q is not a volume name or a path", raw, spec.volume)
	}
	if !isAbsPath(spec.path) {
		return mountSpec{}, fmt.Errorf("--mount %s: the local path must be absolute, got %q", raw, spec.path)
	}
	if isBareDrive(spec.path) {
		spec.path = strings.ToUpper(spec.path) + `\` // "Z:" is a drive; alone it would mean its current directory
	} else {
		spec.path = filepath.Clean(spec.path)
	}
	return spec, nil
}

func isAbsPath(p string) bool {
	return strings.HasPrefix(p, "/") || isBareDrive(p) || winDrivePath.MatchString("x:"+p)
}

// isBareDrive: "Z:" - a Windows drive letter, the local path a mount may take there.
func isBareDrive(p string) bool {
	return len(p) == 2 && p[1] == ':' && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z')
}

// dnsLabel: a workload name a mount can belong to is the same label a -s name
// is (exposeName), since it names the same thing.
func dnsLabel(s string) bool { return exposeName.MatchString(s) }

// resolveMountNames fills in the workload every unnamed mount belongs to: the
// one name -s serves, or the --env-of one. Two -s names and no --env-of is an
// ambiguity to refuse, not to guess.
func resolveMountNames(specs []mountSpec, exposes []tunnel.ExposeSpec, envOf string) ([]mountSpec, error) {
	implied := envOf
	if implied == "" {
		seen := map[string]bool{}
		for _, e := range exposes {
			if !seen[e.Name] {
				seen[e.Name] = true
				if implied != "" {
					implied = "?"
				} else {
					implied = e.Name
				}
			}
		}
	}
	out := make([]mountSpec, 0, len(specs))
	for _, s := range specs {
		if s.name == "" {
			switch implied {
			case "":
				return nil, fmt.Errorf("--mount %s: which workload? name it (--mount <name>:%s:%s), or give -s / --env-of", s.volume, s.volume, s.path)
			case "?":
				return nil, fmt.Errorf("--mount %s: several names are served; name the workload (--mount <name>:%s:%s)", s.volume, s.volume, s.path)
			}
			s.name = implied
		}
		out = append(out, s)
	}
	return out, nil
}

// mintMountPass is the session's SMB secret: 20 random bytes, hex - one
// token, as the verb wants it, and never reused.
func mintMountPass() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// mountReply is what mount-volume answers: where the helper is, by NAME.
// mount-workload adds what its share serves: the cluster paths of the
// workload's file mounts and of its data volumes.
type mountReply struct {
	host, port, share, user string
	files, volumes          []string
}

// mountTarget is everything the OS needs to mount one share: the helper by
// name (what Windows dials, through plug's own DNS), the local forward to it
// (what macOS and Linux dial), and the credential.
type mountTarget struct {
	mountReply
	pass  string
	local string // the forward's address, "" where the OS reaches the name itself
}

func parseMountReply(line string) (mountReply, error) {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "error: ") {
		return mountReply{}, errors.New(strings.TrimPrefix(line, "error: "))
	}
	f := strings.Fields(line)
	if len(f) == 0 || f[0] != "mounted" {
		return mountReply{}, fmt.Errorf("unexpected answer from the agent: %q", line)
	}
	var r mountReply
	for _, kv := range f[1:] {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "host":
			r.host = v
		case "port":
			r.port = v
		case "share":
			r.share = v
		case "user":
			r.user = v
		case "file":
			r.files = append(r.files, v)
		case "volume":
			r.volumes = append(r.volumes, v)
		}
	}
	if r.host == "" || r.port == "" || r.share == "" || r.user == "" {
		return mountReply{}, fmt.Errorf("incomplete answer from the agent: %q", line)
	}
	if err := r.check(); err != nil {
		return mountReply{}, fmt.Errorf("unexpected answer from the agent (%v): %q", err, line)
	}
	return r, nil
}

// check holds an answer to the shape the agent writes it in, before any of it
// is used. These values are not shown, they are ACTED on, with the privilege
// plug mounts with: the user goes into the option string of mount(2), where a
// comma starts another option; the host and the share make a UNC path handed
// to a command line on Windows; a cluster path is joined under the session's
// directory, where a ".." walks out of it and the volume lands on a directory
// of the person's that nobody named. The agent writes a name or an address, a
// port, and two short tokens of its own making: anything else is not its
// answer, whoever sent it.
func (r mountReply) check() error {
	if !mountToken(r.host, ".-_:", 253) {
		return fmt.Errorf("host %q is not a name or an address", r.host)
	}
	if n, err := strconv.Atoi(r.port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("port %q is not a port", r.port)
	}
	if !mountToken(r.share, ".-_", 80) {
		return fmt.Errorf("share %q is not a share name", r.share)
	}
	if !mountToken(r.user, ".-_", 80) {
		return fmt.Errorf("user %q is not a user name", r.user)
	}
	for _, p := range append(append([]string{}, r.files...), r.volumes...) {
		if !clusterPathOK(p) {
			return fmt.Errorf("%q is not a path of the workload", p)
		}
	}
	return nil
}

// mountToken says s is letters and digits, plus the given punctuation after
// its first character, and no longer than max.
func mountToken(s, punct string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case i > 0 && strings.ContainsRune(punct, c):
		default:
			return false
		}
	}
	return true
}

// clusterPathOK says p is an absolute path that stays where it says: no ".."
// element, nothing a terminal or a file name could not carry.
func clusterPathOK(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	for _, el := range strings.Split(p, "/") {
		if el == ".." {
			return false
		}
	}
	return true
}

// mountForward is the local end the OS's SMB client dials: a listener on
// this machine, every connection carried through the tunnel to the helper.
// The target can change (a re-provisioned helper may get a new address), so
// it is read at every accept.
type mountForward struct {
	ln     net.Listener
	target atomic.Pointer[string]
	dial   func(addr string) (net.Conn, error)
	wg     sync.WaitGroup
}

func newMountForward(bind string, target string, dial func(string) (net.Conn, error)) (*mountForward, error) {
	ln, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, fmt.Errorf("cannot listen on %s for the mount: %w", bind, err)
	}
	f := &mountForward{ln: ln, dial: dial}
	f.target.Store(&target)
	f.wg.Add(1)
	go f.serve()
	return f, nil
}

func (f *mountForward) Addr() string { return f.ln.Addr().String() }

func (f *mountForward) Retarget(target string) { f.target.Store(&target) }

func (f *mountForward) serve() {
	defer f.wg.Done()
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			up, err := f.dial(*f.target.Load())
			if err != nil {
				return
			}
			defer up.Close()
			splice(c, up)
		}()
	}
}

func (f *mountForward) Close() {
	f.ln.Close()
	f.wg.Wait()
}

// splice copies both ways until either side ends; the SMB client and the helper
// both close cleanly, so a half-close is enough to let the other side drain.
func splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		} else {
			dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

// mountHelperReady waits for the helper to answer on its port: scheduling and
// the helper's start are seconds, a pod pulling its image can be more. Short dials,
// retried, as the exposes' verify does. Every few seconds the agent is asked
// where the helper stands (mount-status) and the progress line says it - a
// task pending on a constrained node, a pod pulling its image - and when the
// budget runs out that last word is the error, not a bare timeout.
func mountHelperReady(tr sessionTransport, addr string, budget time.Duration, status func() string, p *progress) error {
	deadline := time.Now().Add(budget)
	lastAsk := time.Time{}
	last := ""
	for {
		c, err := tr.DialClusterTimeout(addr, 2*time.Second)
		if err == nil {
			c.Close()
			return nil
		}
		if time.Since(lastAsk) > 3*time.Second {
			lastAsk = time.Now()
			if st := status(); st != "" {
				last = st
				p.step("helper " + st)
			}
		}
		if time.Now().After(deadline) {
			if last != "" {
				return fmt.Errorf("the mount helper did not answer within %s; its state: %s", budget, last)
			}
			return fmt.Errorf("the mount helper at %s did not answer within %s: %v", addr, budget, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// helperStatus asks the agent where the helper stands; "" when it cannot say
// (an agent too old for the verb answers "unknown command", which is no news).
func helperStatus(tr sessionTransport, m *liveMount, agentPort string) string {
	if m.share() && standinOf(m.spec.name) != nil {
		return "" // no helper: the stand-in is up already
	}
	out, err := tr.Exec("mount-status " + m.spec.name + " " + m.spec.volume + " " + agentPort)
	if err != nil || !strings.HasPrefix(out, "status ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(out, "status "))
}

// refusalHint words a helper that turned the agent away (mount-status says
// "refused: <address>, while only <addresses> may connect"): the SMB client
// only ever sees a connection that goes nowhere, and says "timed out". The
// address it names is the one to add, which the agent takes from its
// environment. "" for any other status.
func refusalHint(status string) string {
	r, ok := strings.CutPrefix(status, "refused: ")
	if !ok {
		return ""
	}
	src, _, _ := strings.Cut(r, ",")
	return "the helper refused the agent's connection: it came from " + r + ". Something between them " +
		"rewrites the source address; let it in with PLUG_MOUNT_ALLOW=" + src + " in the agent's environment " +
		"(this restarts the agent, and the sessions on it reconnect)"
}

// mountForwardBind is where the local end of a mount's forward listens: the
// loopback, on a port the OS picks. A var so a test can make the listen fail
// (an unusable port) and watch what the failure leaves behind. Never
// reassigned outside tests.
var mountForwardBind = "127.0.0.1:0"

// mountHelperBudget bounds the wait for a helper to come up: a Swarm or a
// k8s scheduler can take most of a minute to place it (see exposeVerifyBudget
// for the measurements on a signpost, which is the same wait).
const mountHelperBudget = 90 * time.Second

// mountSMB mounts one share at path with the OS's own SMB client and answers
// where it landed; unmountSMB undoes it. Both are vars over the per-OS bodies
// (mount_<os>.go), so the whole of startMounts can be driven without a share
// to mount: what is asked of the agent, what is recorded, what the teardown
// undoes. Never reassigned outside tests.
var (
	mountSMB   = mountSMBShare
	unmountSMB = unmountSMBShare
	// unmountOrphan undoes a mount whose session died, and its server with
	// it: forced where the OS can (unmountOrphanSMB).
	unmountOrphan = unmountOrphanSMB
)

// errNetworkVolumes is macOS refusing the app plug runs under access to
// network volumes (TCC): the share mounts and nothing in it can be read. It
// ends the session before anything is taken over (mount_darwin.go).
var errNetworkVolumes = errors.New("macOS refuses access to network volumes")

// liveMount is one mounted volume, everything its teardown needs.
type liveMount struct {
	spec    mountSpec
	pass    string
	fw      *mountForward
	unmark  func()
	mounted bool
	// agentPort is the liveness port the helper was provisioned under: the
	// sweep keeps the helper while THAT port answers.
	agentPort string
	// host is the helper's name the share was mounted under. Where the OS
	// reaches the helper by that name and not through a forward (Windows), a
	// helper asked for again after a reconnect has another name, and the
	// share is mounted again on it (servedAgain).
	host string
	// leaveOut is, for a workload's share, the paths --no-mount=/a,/b left
	// out, files and volumes alike, as the verb takes them ("" for none).
	leaveOut string
}

// share: this mount is a workload's share (mount-workload), not one volume.
func (m *liveMount) share() bool { return m.spec.volume == workloadShareVolume }

// what names the mount in a line the session says: "/data of geo", or a
// workload's share.
func (m *liveMount) what() string {
	if m.share() {
		return m.spec.name + "'s files and volumes"
	}
	return m.spec.volume + " of " + m.spec.name
}

// startMounts provisions every --mount before the command runs and returns
// the teardown that unmounts them all after it. It asks on the run's own
// connection (runConn), where the forwards and the liveness proof then live
// for the session: a connection of its own was a handshake before every -s,
// including the ones that had nothing to mount.
//
// The liveness proof is a remote forward this session holds - the same
// evidence a signpost carries - whose agent-side port the helper is labelled
// with. Nothing ever connects to it from this side (its local port refuses),
// the agent's sweep only asks whether it still answers.
func startMounts(cfg config, run *runConn) (func(), error) {
	explicit := cfg.mounts
	autoNames := autoMountNames(cfg)
	if cfg.sidecar {
		// Not in a --dockerrun's sidecar, which holds the datapath and runs
		// nothing that would read them: the container's files and volumes are
		// served from the CLI's own session.
		autoNames = nil
	}
	if len(explicit) == 0 && len(autoNames) == 0 {
		return func() {}, nil
	}
	if err := mountSupported(); err != nil && !cfg.dockerRun {
		if len(explicit) > 0 {
			return nil, err
		}
		// The automatic mounts are a default, not a demand: where the OS
		// cannot yet, the session runs without them and says so once.
		info("the workload's volumes are not mounted: %v", err)
		return func() {}, nil
	}
	dockerMounts = nil
	dockerShares = nil
	sweepOrphanMounts()
	tr, err := run.transport()
	if err != nil {
		return nil, err
	}
	live, err := tr.Expose(tunnel.ExposeSpec{Name: "plug-mount", ClusterPort: "0", LocalPort: "1"})
	if err != nil {
		return nil, fmt.Errorf("opening the mount session's liveness forward: %w", err)
	}
	s := &mountSession{cfg: cfg, tr: tr, live: live, kick: make(chan struct{}, 1)}
	// What the workloads mount, from the agent. On Kubernetes, ONE share per
	// workload, its files and its volumes (mountshare.go); otherwise, or when
	// the share cannot be had, each volume under the session dir at its own
	// cluster path. A workload with no volume mounts nothing and costs one
	// line; an agent too old for the verb, likewise.
	dir := ""
	if len(autoNames) > 0 {
		var derr error
		dir, derr = os.MkdirTemp("", "plug-vol-")
		if derr != nil {
			live.Close()
			return nil, derr
		}
		chownToUser(dir)
		for _, name := range autoNames {
			s.shareWorkload(name, dir)
			if s.refused != nil {
				return s.fail(s.refused)
			}
		}
	}
	for _, spec := range explicit {
		if err := s.mountOne(spec); err != nil {
			return s.fail(err)
		}
	}
	if len(s.mounts) == 0 {
		if dir != "" {
			_ = os.Remove(dir) // empty: nothing was mounted under it
		}
		// Nothing to keep alive: the forward goes, the connection stays.
		live.Close()
		return func() {}, nil
	}
	run.busy = true // the helpers live for as long as this connection's forward answers
	s.armRearm()
	return s.stop, nil
}

// mountSession is one session's --mount state: the run's connection, the
// liveness forward the helpers are labelled with, and what is mounted so far.
// startMounts builds it and mounts in order; the re-provisioner keeps reading
// it for the session's lifetime.
type mountSession struct {
	cfg    config
	tr     sessionTransport
	live   exposedMapping
	mounts []*liveMount
	kick   chan struct{} // the re-provisioner's (rearm)
	done   atomic.Bool
	// mu holds the teardown and a mount made again after a reconnect apart:
	// a share mounted again once the session has unmounted would stay.
	mu sync.Mutex
	// refused is why a workload's share ends the session rather than falling
	// back (errNetworkVolumes): the copy and the per-volume mounts would be
	// refused the same way, or hand the command something else.
	refused error
}

// stop is what startMounts returns: unmount, release every helper, forget the
// records, and remove the session directory once nothing is mounted under it.
func (s *mountSession) stop() {
	s.done.Store(true)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.mounts) - 1; i >= 0; i-- {
		m := s.mounts[i]
		if m.mounted {
			if err := unmountSMB(m.spec.path); err != nil {
				info("could not unmount %s: %v - plug doctor --fix will", m.spec.path, err)
			} else {
				info("unmounted %s", m.spec.path)
			}
		}
		if m.fw != nil {
			m.fw.Close()
		}
		if m.share() && standinOf(m.spec.name) != nil {
			// Served by the stand-in, which goes with the name.
		} else if out, err := s.tr.Exec("unmount-volume " + m.spec.name + " " + m.spec.volume + " " + s.live.AgentPort()); err != nil || strings.HasPrefix(out, "error:") {
			info("could not release the mount helper for %s: %s%v", m.spec, out, err)
		}
		if m.unmark != nil {
			m.unmark()
		}
	}
	// The session directory the automatic mounts sat under: removed only
	// once nothing is mounted there any more - a RemoveAll through a live
	// mount would be the volume's files, not the directory. A workload's
	// share is mounted ABOVE its volumes (they are directories in it), so
	// what is checked is every mount point this session made, not only the
	// volumes' paths.
	stillMounted := false
	for _, m := range s.mounts {
		if m.mounted && mountedAt(m.spec.path) {
			stillMounted = true
		}
		if m.share() {
			setWorkloadShare(m.spec.name, nil)
		}
	}
	for name, a := range autoMounts {
		delete(autoMounts, name)
		busy := stillMounted
		for _, m := range a.mounts {
			if mountedAt(m.local) {
				busy = true
			}
		}
		if !busy && a.dir != "" {
			_ = os.RemoveAll(a.dir)
		}
	}
	unpinMountNames(s.cfg)
	// The run's connection is not this session's to close: what it held on it
	// is let go of, and the helpers' liveness with it.
	s.live.Close()
}

// fail ends the session on err: what was mounted is undone, and err handed
// back as startMounts' result.
func (s *mountSession) fail(err error) (func(), error) {
	s.stop()
	return nil, err
}

// mountOne asks the agent for spec's helper, waits for it, and mounts it (or,
// under --dockerrun, hands it to the container). The mount is registered for
// the teardown before anything is asked, so a failure anywhere is undone.
func (s *mountSession) mountOne(spec mountSpec) error {
	m := &liveMount{spec: spec, pass: mintMountPass()}
	if m.pass == "" {
		return errors.New("no entropy to mint the mount credential")
	}
	s.mounts = append(s.mounts, m)
	p := startProgress("mounting " + spec.volume + " of " + spec.name)
	p.step("asking the agent for a helper")
	var reply mountReply
	var target string
	// A reconnect while the helper starts moves the liveness port, and the
	// re-provisioner is not armed yet (armRearm, once every mount is up): a
	// helper left under the old port is a dead session's to the sweep, gone
	// within the minute. So the port is checked once the helper answers, and
	// the helper asked for again under the new one.
	for attempt := 1; ; attempt++ {
		port := s.live.AgentPort()
		var err error
		if reply, err = provisionMount(s.tr, m, port); err != nil {
			p.done("failed")
			return err
		}
		m.agentPort = port
		pinMountName(s.cfg, reply.host)
		target = net.JoinHostPort(reply.host, reply.port)
		p.step("helper " + reply.host + " starting")
		if err := mountHelperReady(s.tr, target, mountHelperBudget, func() string { return helperStatus(s.tr, m, port) }, p); err != nil {
			p.done("failed")
			return err
		}
		if s.live.AgentPort() == port || attempt == 3 {
			break
		}
		p.step("the session reconnected: asking for the helper again")
	}
	p.step("mounting")
	t := mountTarget{mountReply: reply, pass: m.pass}
	if mountUsesForward() || s.cfg.dockerRun {
		fw, err := newMountForward(mountForwardBind, target, s.tr.DialCluster)
		if err != nil {
			// Ended like the other failures here. Left open, the progress
			// line's spinner kept redrawing over the error.
			p.done("failed")
			return err
		}
		m.fw = fw
		t.local = fw.Addr()
	}
	if s.cfg.dockerRun {
		// Not mounted here: handed to the container as a cifs volume the
		// daemon mounts through the forward (dockerMountFlags).
		dockerMounts = append(dockerMounts, dockerMount{spec: spec, target: t})
		p.done("served for the container through " + t.local)
		return nil
	}
	if err := orphanLetGo(spec.path); err != nil {
		p.done("failed")
		return fmt.Errorf("mounting %s of %s: %w", spec.volume, spec.name, err)
	}
	at, err := mountSMB(t, spec.path)
	if err != nil {
		p.done("failed")
		err = fmt.Errorf("mounting %s of %s at %s: %w", spec.volume, spec.name, spec.path, err)
		if why := refusalHint(helperStatus(s.tr, m, m.agentPort)); why != "" {
			err = fmt.Errorf("%w\n      %s", err, why)
		}
		return err
	}
	m.spec.path = at
	m.mounted = true
	m.host = reply.host
	m.unmark = markMounted(m.spec, t.local, net.JoinHostPort(s.cfg.host, s.cfg.port))
	if spec.auto {
		a := autoMounts[spec.name]
		a.mounts = append(a.mounts, volumeMount{cluster: spec.volume, local: at})
		autoMounts[spec.name] = a
	}
	p.done("mounted at " + at + ", read-write, live")
	return nil
}

// rearm asks for every helper again, without waiting for it.
func (s *mountSession) rearm() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// armRearm installs the re-provisioner. A reconnect re-allocates the liveness
// port: every helper is re-provisioned under the new one, or the sweep reaps
// them within the minute. The hook must not block (see Exposed.OnRearm); the
// work happens on its own. Every helper is asked for first, then each is
// waited for (servedAgain): a helper slow to start holds no other one back.
func (s *mountSession) armRearm() {
	poke, kick := s.rearm, s.kick
	s.live.OnRearm(poke)
	// A reconnect between the last helper's start and this hook went unseen:
	// a mount provisioned under a port that is no longer the session's is
	// re-provisioned now, as after any reconnect.
	for _, m := range s.mounts {
		if m.agentPort != s.live.AgentPort() {
			poke()
			break
		}
	}
	go func() {
		for range kick {
			if s.done.Load() {
				return
			}
			type asked struct {
				m     *liveMount
				reply mountReply
				port  string
			}
			var again []asked
			for _, m := range s.mounts {
				port := s.live.AgentPort()
				reply, err := provisionMount(s.tr, m, port)
				if err != nil {
					info("re-provisioning the mount helper for %s after a reconnect: %v", m.spec, err)
					continue
				}
				m.agentPort = port
				pinMountName(s.cfg, reply.host)
				if m.fw != nil {
					m.fw.Retarget(net.JoinHostPort(reply.host, reply.port))
				}
				again = append(again, asked{m, reply, port})
			}
			for _, a := range again {
				s.servedAgain(a.m, a.reply, a.port)
			}
		}
	}()
}

// mountBackBudget bounds the wait for a helper asked for again after a
// reconnect, as mountHelperBudget bounds its first start, and then the tries
// at mounting it again where it is held by name, mountAgainEvery apart.
var (
	mountBackBudget = mountHelperBudget
	mountAgainEvery = 2 * time.Second
)

// mountHeld reports whether the system still holds what is mounted at a path:
// a var over the per-OS reader of the mount table, for the tests.
var mountHeld = mountedAt

// servedAgain is the second half of a re-provision: it waits for the helper
// that was asked for and says the mount is back, as a name says it is reached
// again. Where the OS reaches the helper through plug's forward, the forward
// already points at it and the OS's client reconnects on its own. Where it
// reaches the helper by its NAME (Windows, which has no forward), the helper
// asked for again has another name, the agent naming a helper after the
// session's port: the share is mounted again on it, at the same letter or
// link, so the paths the command holds keep their meaning.
//
// A system may also let a mount go while its server is away (macOS does, of a
// share whose server stayed silent too long). What is left at the path is then
// the empty directory the share was mounted on, where the command would read
// nothing and write files that never reach the cluster. So a mount the system
// no longer holds is mounted again, in place, through the same forward.
func (s *mountSession) servedAgain(m *liveMount, reply mountReply, port string) {
	stale := func() bool { return s.done.Load() || s.live.AgentPort() != port }
	back, err := helperBack(s.tr, net.JoinHostPort(reply.host, reply.port), mountBackBudget, stale)
	if err != nil {
		info("WARNING %s: not served after reconnect: %v", m.what(), err)
		return
	}
	if !back {
		return
	}
	byName := m.fw == nil
	if !m.mounted || byName && m.host == reply.host || !byName && mountHeld(m.spec.path) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.done.Load() {
			info("%s: served again after reconnect", m.what())
		}
		return
	}
	// Held by name. The helper answers the agent, which is not yet the OS
	// finding its name: that goes through the machine's datapath, whose own
	// connection to a restarted agent may come back seconds after this
	// session's (Windows said "the network name cannot be found" to the first
	// try, on a helper that was up). So the mount is tried until it holds, for
	// as long as the helper is still the session's. The old mapping goes
	// first, once; the teardown is let in between two tries.
	//
	// Let go by the system: there is no mapping to undo, and the mount goes
	// back where it was, through the forward that already leads to the helper.
	target := mountTarget{mountReply: reply, pass: m.pass}
	if !byName {
		target.local = m.fw.Addr()
	}
	deadline := time.Now().Add(mountBackBudget)
	undone := false
	for {
		s.mu.Lock()
		if s.done.Load() {
			s.mu.Unlock()
			return
		}
		if !undone && byName {
			if err := unmountSMB(m.spec.path); err != nil {
				s.mu.Unlock()
				info("WARNING %s: still mounted on the helper that is gone, after reconnect: %v", m.what(), err)
				return
			}
		}
		undone = true
		_, err := mountSMB(target, m.spec.path)
		if err == nil {
			m.host = reply.host
			if byName {
				info("%s: served again after reconnect", m.what())
			} else {
				info("%s: served again after reconnect, mounted again at %s (the system had let it go while its server was away)", m.what(), m.spec.path)
			}
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		if stale() {
			return
		}
		if time.Now().After(deadline) {
			info("WARNING %s: could not be mounted again at %s after reconnect: %v", m.what(), m.spec.path, err)
			return
		}
		time.Sleep(mountAgainEvery)
	}
}

// helperBack waits for a helper asked for again after a reconnect to answer,
// for as long as it is still the one the session wants: stale says a later
// reconnect asked for another, or the session is over, and then there is
// nothing to say of this one (false, nil).
func helperBack(tr sessionTransport, addr string, budget time.Duration, stale func() bool) (bool, error) {
	deadline := time.Now().Add(budget)
	for {
		if stale() {
			return false, nil
		}
		c, err := tr.DialClusterTimeout(addr, 2*time.Second)
		if err == nil {
			c.Close()
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("its helper at %s did not answer within %s: %v", addr, budget, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// autoMountNames are the workloads whose volumes are mounted by default: the
// names -s takes over and the --env-of one, unless --no-mount said no.
func autoMountNames(cfg config) []string {
	if cfg.mountPolicy.off {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, e := range cfg.exposes {
		add(e.Name)
	}
	add(cfg.envPolicy.from)
	return out
}

// provisionMount asks the agent for the helper, under this session's current
// liveness port and the session's credential.
func provisionMount(tr sessionTransport, m *liveMount, agentPort string) (mountReply, error) {
	if m.share() {
		r, _, err := provisionShare(tr, m, agentPort)
		return r, err
	}
	out, err := tr.Exec("mount-volume " + m.spec.name + " " + m.spec.volume + " " + agentPort + " " + m.pass)
	if err != nil {
		return mountReply{}, fmt.Errorf("asking the agent to mount %s of %s: %w", m.spec.volume, m.spec.name, err)
	}
	return parseMountReply(out)
}

// ── Records: what a crash leaves behind ──────────────────────────────────────

func mountsDir() string { return filepath.Join(plugDir(), "mounts") }

// mountRecord is what a session leaves about a mount, so the next run and
// doctor can tell a live mount from a dead one and unmount the latter.
type mountRecord struct {
	pid     int
	path    string
	spec    string
	local   string // the forward's address the OS client was pointed at
	cluster string // host:port of the agent the volume comes from
	auto    bool   // placed by plug (a takeover's data volumes), not asked for
	file    string
}

// markMounted records this process as holding path mounted, and returns the
// cleanup that forgets it. The file is named by the path, folded (a path is
// not a file name): one record per mountpoint.
func markMounted(spec mountSpec, local, cluster string) func() {
	file := filepath.Join(mountsDir(), recordName(spec.path))
	auto := "no"
	if spec.auto {
		auto = "yes"
	}
	body := fmt.Sprintf("pid = %d\npath = %s\nspec = %s\nlocal = %s\ncluster = %s\nauto = %s\n",
		os.Getpid(), spec.path, spec, local, cluster, auto)
	// The user's file, written and removed through the store every privileged
	// write under the home goes through (openUserDir). A refusal there costs
	// the record, not the mount.
	if err := writeUserFile(file, []byte(body), 0o600); err != nil {
		var foreign *foreignPath
		if errors.As(err, &foreign) {
			info("this mount is not recorded under %s, so plug doctor will not list it: %v", mountsDir(), err)
		}
		return func() {}
	}
	return func() { _ = removeUserFile(file) }
}

func recordName(path string) string {
	sum := hex.EncodeToString([]byte(filepath.ToSlash(path)))
	if len(sum) > 120 {
		// Cut short, the name is no longer the path's. The automatic mounts of
		// one workload all sit under the session directory, and on macOS that
		// prefix alone (/var/folders/<xx>/<id>/T/plug-vol-<n>/) is past the cut:
		// two volumes wrote ONE record, and the sweep after a crash saw one
		// mount. The head stays readable; the tail is a digest of the whole.
		d := sha256.Sum256([]byte(filepath.ToSlash(path)))
		sum = sum[:88] + hex.EncodeToString(d[:16])
	}
	return sum
}

// mountRecords reads every record left under ~/.plug/mounts.
func mountRecords() []mountRecord {
	entries, err := os.ReadDir(mountsDir())
	if err != nil {
		return nil
	}
	var out []mountRecord
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		file := filepath.Join(mountsDir(), e.Name())
		b, err := readUserOwnedFile(file)
		if err != nil {
			continue
		}
		r := mountRecord{file: file}
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, " = ")
			if !ok {
				continue
			}
			switch k {
			case "pid":
				r.pid, _ = strconv.Atoi(v)
			case "path":
				r.path = v
			case "spec":
				r.spec = v
			case "local":
				r.local = v
			case "cluster":
				r.cluster = v
			case "auto":
				r.auto = v == "yes"
			}
		}
		if r.path != "" {
			out = append(out, r)
		}
	}
	return out
}

// orphanMounts are the records whose session is gone: a dead pid. Whether the
// path is still mounted is the next question, and the OS's to answer.
func orphanMounts(records []mountRecord, alive func(int) bool) []mountRecord {
	var out []mountRecord
	for _, r := range records {
		if r.pid == 0 || !alive(r.pid) {
			out = append(out, r)
		}
	}
	return out
}

// doctorMounts is the doctor's view of the same records: a mount whose
// session is gone and whose path is still mounted is the one thing a crash
// can leave on this machine that no next run cleans by itself unless it
// mounts again; --fix unmounts it. A record with nothing mounted is just
// forgotten. The verdict is pure, so it is tested without a mount.
func doctorMounts(add func(check)) {
	orphans := orphanMounts(mountRecords(), processAlive)
	var stale []mountRecord
	for _, r := range orphans {
		if mountedAt(r.path) {
			stale = append(stale, r)
		} else {
			_ = os.Remove(r.file)
		}
	}
	if len(stale) == 0 {
		return
	}
	if doctorFix {
		var failed []string
		for _, r := range stale {
			if _, err := retireOrphanMount(r.path); err != nil {
				failed = append(failed, r.path+" ("+err.Error()+")")
				continue
			}
			_ = os.Remove(r.file)
		}
		add(mountsVerdict(len(stale)-len(failed), failed))
		return
	}
	var paths []string
	for _, r := range stale {
		paths = append(paths, r.path)
	}
	add(mountsVerdict(0, paths))
}

// mountsVerdict is the check doctorMounts reports: how many stale mounts were
// unmounted, and which remain (or, without --fix, which there are).
func mountsVerdict(fixed int, remaining []string) check {
	c := check{area: "local", name: "live mounts"}
	switch {
	case len(remaining) == 0:
		c.status, c.detail = stOK, fmt.Sprintf("%d mount(s) left by a dead session unmounted", fixed)
	case fixed == 0 && !doctorFix:
		c.status = stFail
		c.detail = fmt.Sprintf("%d mount(s) left by a session that died: %s", len(remaining), strings.Join(remaining, ", "))
		c.remedy = "plug doctor --fix   (unmounts them; or by hand: umount <path>)"
	default:
		c.status = stFail
		c.detail = fmt.Sprintf("%d unmounted; still mounted: %s", fixed, strings.Join(remaining, ", "))
		c.remedy = "unmount by hand (umount <path>; on macOS diskutil unmount <path>), then plug doctor again"
	}
	return c
}

// sweepOrphanMounts is what a run does before mounting anything: a previous
// session that died with a mount up left it there, and mounting over it would
// fail on a busy path. Unmount what is dead, forget it, say so.
//
// Bounded where the OS would hang on it: macOS smbfs waits about ten minutes
// on a mount whose server is gone, and that must not become the wait of the
// session starting now. Past orphanUnmountWait the unmount is left to finish
// on its own and the session goes on. Linux CIFS gives up in seconds and its
// unmount completes, so there the sweep waits for it (orphanUnmountWait 0).
func sweepOrphanMounts() {
	for _, r := range orphanMounts(mountRecords(), processAlive) {
		was, err := retireOrphanMount(r.path)
		if err != nil {
			info("a previous session left %s mounted and it cannot be unmounted: %v (plug doctor --fix)", r.path, err)
			continue
		}
		if was {
			info("unmounted %s, left by a previous session", r.path)
		}
		_ = os.Remove(r.file)
	}
}

// orphanUnmountWait bounds retiring one dead session's mount; 0 waits for
// the OS (orphanUnmountBound, per OS).
var orphanUnmountWait time.Duration = orphanUnmountBound

// retireOrphanMount unmounts what a dead session left at path, if anything is
// mounted there, within orphanUnmountWait. was says whether something was.
func retireOrphanMount(path string) (was bool, err error) {
	type result struct {
		was bool
		err error
	}
	unmount, held := unmountOrphan, mountHeld // read here: the goroutine may outlive the call
	if orphanUnmountWait <= 0 {
		if !held(path) {
			return false, nil
		}
		return true, unmount(path)
	}
	done := make(chan result, 1)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		if !held(path) {
			done <- result{}
			return
		}
		done <- result{true, unmount(path)}
	}()
	select {
	case r := <-done:
		return r.was, r.err
	case <-time.After(orphanUnmountWait):
		// Left to finish, and remembered: a mount asked for at this very path
		// waits for it rather than for the system's refusal (orphanLetGo).
		orphansPending.Store(filepath.Clean(path), gone)
		return true, fmt.Errorf("its server is gone and the system is still giving up on it after %s", orphanUnmountWait)
	}
}

// orphansPending are the dead sessions' mounts whose unmount outlived its
// wait: the path, and what closes once the system has let go of it.
var orphansPending sync.Map

// orphanLastWait is what a mount still gives the system to let go of a dead
// session's share at its path, once its helper is ready.
var orphanLastWait = 3 * time.Second

// orphanLetGo is asked just before a mount: is a dead session's share still
// being let go of at this path? The unmount the sweep started goes on beside
// the session, and the seconds a helper takes to start are often all it
// needed. Mounting before it returns is refused by the system ("Resource
// busy") with nothing to tell the developer why, so the mount waits for it a
// moment more, and past that says what is in the way and what to do.
func orphanLetGo(path string) error {
	key := filepath.Clean(path)
	v, pending := orphansPending.Load(key)
	if !pending {
		return nil
	}
	select {
	case <-v.(chan struct{}):
		orphansPending.Delete(key)
		return nil
	case <-time.After(orphanLastWait):
		return fmt.Errorf("a previous session's share is still mounted at %s: its server is gone and the system has not let go of it yet. Run the command again in a moment, or plug doctor --fix", path)
	}
}
