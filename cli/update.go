package main

// plug update - walk plug's distribution chain upstream. The agent's image IS
// the distribution point (the CLI installs FROM the agent), so an update is two
// hops: ask the agent to refresh ITSELF from its registry (each backend knows
// how - k8s rolls its Deployment, Swarm re-resolves its service tag, a plain
// container pulls and hands back the recreate command), then refresh THIS
// launcher from the now-current agent and re-apply the privileged grant
// (setuid/caps). On Windows nothing extra is needed: the datapath service
// starts on demand from the same plug.exe, so the next session simply runs the
// new binary - the service-vs-launcher version gap, closed.
//
// Live sessions ride it out by design: when the agent rolls, every transport
// reconnects and re-arms its -s forwards (the self-heal path) on the new agent.

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func cmdUpdate(args []string) {
	var profile, host, port, want string
	var force bool
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--force":
			// The agent refuses to move a deployment to a release OLDER than
			// the one it runs unless told that this is meant: a rollback is a
			// deliberate act, not a typo in a tag.
			force = true
		case "-p", "--profile":
			profile = flagValue(args, &i)
		case "-H", "--host":
			host = flagValue(args, &i)
		case "--port":
			port = flagValue(args, &i)
		default:
			// The one positional: which tag the deployment should carry from now
			// on. `tag` means the newest release; anything else is a tag name -
			// latest, main, feat-09 - and the agent checks it exists before
			// repointing anything.
			if strings.HasPrefix(args[i], "-") || want != "" {
				fatal("usage: plug update [-p profile] [<tag>|tag|latest] [--force]")
			}
			want = args[i]
		}
	}
	cfg, label := updateTarget(profile, host, port)

	before, beforeKey, err := agentVersionAndKey(cfg)
	if err != nil {
		fatal("cannot reach the agent at %s:%s: %v", cfg.host, cfg.port, err)
	}
	info("agent v%s at %s", shortVersion(before), label)
	// Decided here, by what this cluster's agent announces, and not by which
	// flavour the plug on this machine is: one plug serves every profile.
	if hostedVersion(before) {
		fatal("plug update does not apply to %s: %s", label, gatewayDecides)
	}

	// An agent from before this existed runs `self-update <tag>` as a plain
	// self-update: it ignores the word and refreshes along the tag it already
	// carries. That is the worst possible outcome - the channel silently does
	// not change while the command reports success - so refuse on the version
	// rather than let it happen.
	if want != "" {
		if versionBefore(before, 2, 5) {
			how := "plug update"
			if profile != "" {
				how = "plug -p " + profile + " update"
			}
			fatal("switching the channel needs an agent ≥ 2.5 - this cluster runs v%s, which would ignore\n"+
				"      %q and just refresh itself. Bring it up first: %s", before, want, how)
		}
		info("switching this cluster to %s", updateTargetWord(want))
	}
	after := before
	verdict := clientSideUpdate(cfg, before, want, force)
	if verdict == "" {
		verdict = askSelfUpdate(cfg, want)
	}
	switch updateWord(verdict) {
	case "updating":
		info("agent: %s", verdict)
		var restarted bool
		after, restarted = waitNewVersion(cfg, before, beforeKey)
		switch {
		case after != before:
			info("agent updated: v%s → v%s", shortVersion(before), shortVersion(after))
		case restarted:
			// A new instance answered with the version the old one had: the
			// rollout landed, on the build the tag already named.
			info("agent restarted on the same build, v%s: its tag names what it already ran", shortVersion(after))
		case want != "":
			// Switching channels does not have to change the version - `latest`
			// and the newest release routinely name the same build. The image
			// moved either way, which is what was asked for; only say where to
			// look if the rollout is what has not landed.
			info("agent is on %s, still v%s - expected if that tag names the same build; "+
				"otherwise the rollout has not landed yet (docker service ps <service> / "+
				"kubectl rollout status deployment/<name>)", updateTargetWord(want), after)
		default:
			// The agent named the image it moved to before rolling, so a version
			// that has not changed is no longer "maybe a pin": the rollout itself
			// is stuck or slow. Point at where that is visible.
			info("agent still v%s after 90s - the rollout has not landed yet. Check it cluster-side "+
				"(docker service ps <service> / kubectl rollout status deployment/<name>): a pull that "+
				"cannot reach the registry, or a task that keeps restarting, both look like this.", before)
		}
	case "current", "pulled":
		info("agent: %s", verdict)
	default:
		// Two updates racing is already serialized cluster-side - Swarm's
		// service update carries the spec's version index (compare-and-swap),
		// so the loser gets "out of sequence". Say what that means instead of
		// relaying the rpc noise: someone else's update won, and won cleanly.
		if strings.Contains(verdict, "out of sequence") {
			fatal("another update reached the cluster first - let it finish, then check: plug version -p <profile>")
		}
		if strings.Contains(verdict, "unknown command") || strings.Contains(verdict, "not found") {
			// A pre-2.3 agent can't refresh itself - but it CAN still serve its
			// binaries, so the launcher hop below stays worth doing (align on
			// what this cluster runs today).
			info("the agent (v%s) predates self-update (needs plug ≥ 2.3) - redeploy the softwarity/plug image once; plug update takes over from there", before)
		} else {
			fatal("agent: %s", strings.TrimPrefix(verdict, "error: "))
		}
	}

	if err := updateLauncher(cfg, after); err != nil {
		fatal("%v", err)
	}
	repairOrphanResolver()
	if after != before {
		reportDatapathLag()
	}
}

// reportDatapathLag says what the update does NOT change: a running datapath
// keeps the core it started with, for its whole life. It is not a problem to
// fix - nothing is broken, and it will pick the new core up by itself - but
// staying silent is how someone updates, sees no difference, and starts
// hunting. `plug down` is deliberately not offered here: it would leave those
// sessions without a datapath, which is worse than waiting.
//
// Said only when the agent moved. An update that found everything current
// brought no new core, so there is no lag it caused; counting the open
// sessions anyway read as "close them before you can go on" to someone about
// to plug into another cluster, with a daemon already on that very version.
func reportDatapathLag() {
	if m := datapathLagMessage(liveSessions()); m != "" {
		info("%s", m)
	}
}

// datapathLagMessage is the wording, separated from the counting so it can be
// tested - and so the one rule that matters can be asserted: it must never send
// anyone to `plug down`. That command strands the very sessions it would be
// asking about, and advising it as an update step is the mistake this whole
// change exists to undo.
func datapathLagMessage(sessions int) string {
	if sessions == 0 {
		return "" // nothing running: the next launch starts fresh on the new core
	}
	return fmt.Sprintf("%d plug session(s) are running: their datapath keeps the core it started with.\n"+
		"      Close them ALL and it stops on its own ~30s later - the next launch uses what the agent now serves.", sessions)
}

// downStrandsSessions is what `plug down` must say BEFORE killing the daemon:
// the sessions keep running while the ground disappears under them - their
// connections drop, cluster names stop resolving, and nothing restarts them.
// Empty when there is nothing to strand.
func downStrandsSessions(sessions int) string {
	if sessions == 0 {
		return ""
	}
	return fmt.Sprintf("%d plug session(s) are running - they lose their datapath and must be relaunched.\n"+
		"      To pick up a new core instead, just close them: the daemon stops by itself ~30s later.", sessions)
}

// fetchWithRetry runs fetch up to attempts times, pausing delay(n) between
// tries, and returns the last error if none succeed. The fetch is injected so
// the policy can be tested without a cluster - how many tries, and that a late
// success still counts.
//
// Deliberately NOT inside getDownload: everywhere else, a failed download has a
// caller that already handles it (ensureVersion falls back to the launcher and
// says so). Here there is no fallback and the timing problem is one we created,
// so the retry belongs here rather than being spread over every download.
func fetchWithRetry(fetch func() ([]byte, error), attempts int, delay func(int) time.Duration) ([]byte, error) {
	var err error
	for i := 1; i <= attempts; i++ {
		var data []byte
		if data, err = fetch(); err == nil {
			return data, nil
		}
		if i < attempts {
			time.Sleep(delay(i))
		}
	}
	return nil, err
}

// updateWord is the agent's one-word verdict (the protocol's first token).
func updateWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

// updateTarget resolves WHICH cluster to update: -H directly, -p by name, or
// the sole profile. Several profiles → name one (an update is a mutation; never
// guess the target). No wizard here - update meets existing clusters only.
func updateTarget(profile, host, port string) (config, string) {
	if host != "" {
		p := port
		if p == "" {
			p = defaultPort
		}
		return config{host: host, port: p}, host + ":" + p
	}
	name := profile
	if name == "" {
		names := listProfiles()
		switch len(names) {
		case 0:
			fatal("no profile configured - install from a cluster first, or: plug update -H <host>")
		case 1:
			name = names[0]
			info("using profile %q", name)
		default:
			fatal("several profiles (%s) - pick the cluster to update: plug update -p <name>", strings.Join(names, ", "))
		}
	}
	cfg, err := readProfileSoft(name)
	if err != nil {
		fatal("profile %q: %v", name, err)
	}
	if port != "" {
		cfg.port = port
	}
	return cfg, fmt.Sprintf("%s (%s:%s)", name, cfg.host, cfg.port)
}

// clientSideUpdate is `plug update`'s fast path: ask the agent WHICH image it
// carries (info), resolve the target against that image's own registry from
// THIS machine, and hand the agent an already checked tag to APPLY. The lookup
// is the same either way - what changes is where it runs from: the agent's
// leaves the cluster through the Docker Desktop VM, whose DNS follows the
// plugged workstation's (measured: ~31s per registry round-trip); this
// process's rides the stub straight to the saved upstream (~1s).
//
// Returns the agent's verdict line, or "" to fall back to the agent-side
// lookup: an agent from before `info` named its image, a registry only the
// cluster can reach, a moving tag whose currentness is a digest question only
// the cluster can answer, or an agent from before `apply` existed.
func clientSideUpdate(cfg config, before, want string, force bool) string {
	tr, err := dialVerbs(cfg.host, cfg.port, cfg.authKeys())
	if err != nil {
		fatal("cannot reach the agent to update it: %v", explainRefusal(cfg, err))
	}
	defer tr.Close()
	out, err := tr.Exec("info")
	if err != nil || !strings.HasPrefix(out, "version=") {
		return ""
	}
	img := ""
	for _, f := range strings.Fields(out) {
		if v, ok := strings.CutPrefix(f, "image="); ok {
			img = v
		}
	}
	if img == "" {
		return ""
	}
	host, repo, _ := parseImageRef(img)
	tags, err := registryTags(host, repo)
	if err != nil {
		info("cannot list %s from this machine (%v) - asking the agent to do the lookup", repo, err)
		return ""
	}
	apply, current, errMsg, delegate := decideClient(img, before, want, tags)
	switch {
	case delegate:
		return ""
	case errMsg != "":
		fatal("%s", errMsg)
	case current != "":
		return "current " + current
	}
	verb := "self-update apply " + apply
	if force {
		verb += " force"
	}
	verdict, err := tr.Exec(verb)
	if err != nil {
		fatal("asking the agent: %v", err)
	}
	if strings.Contains(verdict, "usage: self-update") {
		return "" // an agent from before `apply` - let it do its own lookup
	}
	if strings.Contains(verdict, "rollback is refused") {
		// The agent's wording names its own verb; say it in this command's.
		fatal("%s is older than the release this cluster runs. A rollback has to be asked for:\n"+
			"      plug update %s --force", apply, apply)
	}
	return verdict
}

// askSelfUpdate runs the agent's self-update verb over the tunnel user and
// returns its one-line verdict.
func askSelfUpdate(cfg config, want string) string {
	tr, err := dialVerbs(cfg.host, cfg.port, cfg.authKeys())
	if err != nil {
		fatal("cannot reach the agent to update it: %v", explainRefusal(cfg, err))
	}
	defer tr.Close()
	info("asking the agent to refresh itself (a registry pull can take a minute)…")
	verb := "self-update"
	if want != "" {
		verb += " " + want
	}
	out, err := tr.Exec(verb)
	if err != nil {
		fatal("asking the agent: %v", err)
	}
	if out == "" {
		fatal("no answer from the agent - it may predate self-update (needs plug ≥ 2.3): redeploy the softwarity/plug image once")
	}
	return out
}

// agentRollWait bounds the wait for a redeployed agent to answer with its new
// version, polled every agentRollPoll: an image pull plus a rolling restart on
// a slow node is most of a minute, and the poll is one dial each time.
const agentRollWait = 90 * time.Second

var agentRollPoll = 3 * time.Second // a var only so a test does not sit through it

// waitNewVersion polls the agent version while its redeploy rolls, and returns
// the first version that differs from before (early exit), or before after the
// timeout - the caller words that case honestly (already newest, or a pinned
// tag: the poll cannot tell those apart, only the registry knows).
//
// restarted reports the other early exit: a NEW instance (a host key other
// than beforeKey) answering with the same version. The rollout has landed and
// the tag named the build already running; waiting out the 90s for a version
// that cannot come only ended in a warning that the rollout was stuck.
func waitNewVersion(cfg config, before, beforeKey string) (after string, restarted bool) {
	info("waiting for the new agent to come up…")
	deadline := time.Now().Add(agentRollWait)
	for time.Now().Before(deadline) {
		time.Sleep(agentRollPoll)
		v, key, err := agentVersionAndKey(cfg)
		if err != nil {
			continue // mid-roll - keep waiting
		}
		if v != before {
			return v, false
		}
		if beforeKey != "" && key != "" && key != beforeKey {
			return v, true
		}
	}
	return before, false
}

// updateLauncher refreshes THIS binary to the agent's exact build - in EVERY
// direction. The cluster has always been the truth for the cores (each session
// runs the agent's version, older included - `plug update 2.3.0` documents the
// downgrade), and the launcher now honours the same contract instead of the
// opposite one. The old policy refused dev builds and refused downward moves;
// for anyone whose cluster follows the main channel that froze the launcher for
// good - every other component moved while `plug update` politely declined -
// and wanting an earlier version is a legitimate thing to test, not a mistake
// to be protected from. This is an explicit command: it says which way it went,
// and running it against a newer cluster is the equally explicit way back.
//
// It returns rather than exits, and the distinction carries the policy. The
// agent roll that precedes this call SUCCEEDED, so every refusal below has to
// choose between two honest outcomes: "the cluster is updated, this binary is
// not, and here is why" (a nil return after saying so) and "something is wrong
// with what the agent served" (an error, which cmdUpdate turns into a fatal).
// Age falls in the first bucket; tampering in the second. Neither ever
// replaces the binary: that only happens once admitPrivilegedBytes, the same
// decision ensureVersion makes for the core, has passed the bytes.
func updateLauncher(cfg config, remote string) error {
	replace, why := launcherFollow(version, remote)
	info("%s", why)
	if !replace {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	// The VERSION moved; the BINARY may not have. launcherFollow compares numbers,
	// which is all it can see, but the launcher is a thin thing (pick a version,
	// verify a digest, exec the core) and it goes untouched across most releases.
	// Replacing it anyway costs a 9MB download and, worse, swaps a setuid root
	// file for an identical one. The agent already publishes what each build must
	// hash to (ensureVersion asks on every launch), so ask and compare.
	//
	// A digest the agent cannot give is where the old code went wrong: it took
	// "unknown" as "go on and replace", skipping the hash and the signature on
	// the way, and regrantPrivilege then made the result setuid root. There is no
	// fall-through any more. No digest, no replacement, and the message says so.
	osArch := runtime.GOOS + "-" + runtime.GOARCH
	att, derr := fetchDigest(cfg, osArch)
	if derr != nil {
		info("the agent is now v%s, but this plug will not replace itself: %v", shortVersion(remote), digestRefusal(derr, "the launcher"))
		return nil
	}
	if got, herr := fileSHA256(self); herr == nil && got == att.sha256 {
		info("launcher is already this exact build (same bytes), nothing to replace")
		return nil
	}
	// Retry, because we CAUSED the instability we are about to hit: the agent was
	// just rolled, it already answers "which version?" from the new pod, and the
	// very next connection can still land while the endpoint is switching over.
	// One i/o timeout there failed the whole update at its last step, with the
	// cluster already migrated, the worst possible place to give up.
	data, err := fetchWithRetry(func() ([]byte, error) {
		return getDownload(cfg, osArch, shortVersion(remote))
	}, 3, func(attempt int) time.Duration { return time.Duration(attempt) * 2 * time.Second })
	if err != nil {
		return fmt.Errorf("downloading %s: %v", shortVersion(remote), err)
	}
	if len(data) < minBinarySize || !looksLikeBinary(data) {
		return fmt.Errorf("downloaded launcher looks invalid (%d bytes)", len(data))
	}
	// Hash AND signature, because of what happens a few lines below: these bytes
	// overwrite the plug binary itself, and regrantPrivilege then hands the result
	// setuid root (macOS) or CAP_SYS_ADMIN (Linux). A digest only says the
	// download matches what this agent announced, and the agent is whoever the
	// caller pointed at. This is the difference between updating plug and
	// installing somebody else's binary as root, permanently.
	got := fmt.Sprintf("%x", sha256.Sum256(data))
	if serr := admitPrivilegedBytes(att, nil, osArch, got, "launcher v"+shortVersion(remote)); serr != nil {
		// Too old to sign is not a reason to die here: the agent roll above
		// SUCCEEDED, and the only thing left undone is following it locally.
		// Killing the process would have thrown that away and reported failure
		// for an update that landed. Say what cannot be done and why, and stop.
		if errors.Is(serr, errUnsignedCore) {
			info("the agent is now v%s, but this plug will not replace itself with what that\n"+
				"      version serves: those binaries are unsigned, and replacing this binary means\n"+
				"      granting the result setuid root. The cluster is updated; redeploy a signed\n"+
				"      softwarity/plug image and run plug update again to follow it locally.", shortVersion(remote))
			return nil
		}
		return serr
	}
	if err := replaceBinary(self, data, regrantPrivilege); err != nil {
		// On Windows the directory holding this binary is deliberately writable by
		// administrators only, because a SYSTEM service executes it (see
		// protectServiceBinary). A permission error here is that decision showing
		// up, not a bug, and saying so beats "access denied" on a path.
		if runtime.GOOS == "windows" && os.IsPermission(err) {
			return fmt.Errorf("replacing %s: %v\n"+
				"      That directory is writable by administrators only, on purpose: the plug\n"+
				"      SYSTEM service runs this binary, so a file anyone could rewrite would be\n"+
				"      a way to become SYSTEM. Re-run `plug update` from an elevated shell.", self, err)
		}
		return fmt.Errorf("replacing %s: %v", self, err)
	}
	if runtime.GOOS == "windows" {
		// wintun.dll lives beside the exe and comes from the agent too. It is
		// loaded by the SYSTEM service that runs this exe, so it goes through the
		// same attestation as the exe did (wintun.go): an agent that cannot vouch
		// for it leaves the existing driver alone, and the message says so. A
		// working driver beside a freshly updated exe beats no driver at all, and
		// unverified bytes beside a SYSTEM binary beat nothing.
		if err := refreshWintun(cfg, filepath.Dir(self)); err != nil {
			info("wintun.dll was not refreshed (the one already installed stays): %v", err)
		}
		// And the directory, with what was just written in it, back under lock
		// when a service runs from it (relockServiceDir).
		relockServiceDir(self)
	}
	// Granted inside replaceBinary, on the new file before it is moved into place.
	// Doing it here, on the target path after the rename, was the window this
	// closed.
	if v := launcherAnswersVersion(self); v != "" && v != remote {
		info("warning: %s answers v%s, expected v%s", self, v, remote)
		return nil
	}
	info("launcher updated: %s → %s (%s)", shortVersion(version), shortVersion(remote), self)
	return nil
}

// launcherAnswersVersion runs the freshly installed binary and reads the
// version it reports, "" when it cannot be run. A var for one reason: the test
// of the replacement policy installs nothing real, so it has nothing to run.
// Never reassigned outside tests.
var launcherAnswersVersion = func(self string) string {
	out, err := exec.Command(self, "version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// launcherFollow is the whole policy, pure so it is testable: does `plug
// update` replace this binary with the agent's, and what does it say either
// way. One rule - the launcher matches the agent it was just asked to update,
// exactly, dev builds and downgrades included. The only refusal left is
// "nothing to do".
func launcherFollow(local, remote string) (replace bool, why string) {
	if local == remote {
		return false, fmt.Sprintf("launcher already matches the agent (%s)", shortVersion(local))
	}
	if releaseLess(remote, local) {
		return true, fmt.Sprintf("following this cluster DOWN: launcher v%s → v%s - its agent is the reference; "+
			"update against a newer cluster to move back up", local, remote)
	}
	return true, fmt.Sprintf("following this cluster: launcher %s → %s", shortVersion(local), shortVersion(remote))
}

// replaceBinary swaps target for data without ever leaving the path empty.
// Unix: rename over it - atomic, and allowed even when the current file is the
// root-owned setuid helper (renaming needs the DIRECTORY, which is ours).
// Windows: the running exe can't be overwritten but CAN be renamed aside, so
// park it as .old, slot the new one in, roll back if that fails.
// grant, when set, is handed the path of the new binary BEFORE it is moved into
// place. That ordering is the whole point. The privilege used to be granted after
// the rename, on the target PATH: between the two, anyone able to write the
// directory (and plug installs into ~/.local/bin, which the user owns) could put
// their own file there and have sudo hand IT setuid root or CAP_SYS_ADMIN. Doing
// it first means the inode that arrives at the destination is the one we wrote,
// already privileged, and there is no in-between to race.
//
// And grant is handed the FILE, still open, not its name. The temporary name
// lives in that same directory for as long as the bytes take to write, and a
// file moved over it in that time would have received the chown and the setuid
// bit meant for ours: a grant by path is the same window, one step earlier. On
// the descriptor the privilege can only land on the bytes written here.
//
// replaceBinary is the var the product calls, replaceBinaryFile the body: a
// seam, so the test of the replacement policy can watch whether the launcher is
// replaced without an installer running. Never reassigned outside tests.
var replaceBinary = replaceBinaryFile

// makeExecutable gives a binary plug has just written its mode. A var for the
// tests: a filesystem that refuses the mode is not one a test can ask for.
var makeExecutable = func(f *os.File) error { return f.Chmod(0o755) }

func replaceBinaryFile(target string, data []byte, grant func(*os.File)) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".plug-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// Said here, before the binary in place is touched: installed without its
	// mode, the new plug would be a file the shell refuses to run.
	if err := makeExecutable(tmp); err != nil {
		tmp.Close()
		return fmt.Errorf("making the new binary executable: %w", err)
	}
	if grant != nil {
		grant(tmp)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return os.Rename(tmp.Name(), target)
	}
	old := target + ".old"
	_ = os.Remove(old) // a previous update's leftover, if it unlocked since
	if err := os.Rename(target, old); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		_ = os.Rename(old, target) // roll back - never leave no binary at all
		return err
	}
	_ = os.Remove(old) // best-effort: still locked while this process runs
	return nil
}

// regrantPrivilege re-applies what the install granted, on f, which is the NEW
// binary, still open, before it is moved into place (see replaceBinary): a
// fresh file has none of it. Where plug can grant it itself (macOS, already
// root) it does so on the descriptor; sudo is another process and can only be
// given the name. One sudo on unix (prompted only when a terminal
// is there to answer); on Windows there is nothing to re-grant: the service's
// binPath still points at this exe, and the service starts on demand, so the
// next session runs the new binary.
//
// No shell. It used to build a command string and run it through `sudo sh -c`,
// interpolating the path between single quotes: an install path containing an
// apostrophe closed the quote and the rest ran as root. Nothing here needs a
// shell, so there is none, and the path travels as one argv element that no
// quoting can split.
func regrantPrivilege(f *os.File) {
	path := f.Name()
	switch runtime.GOOS {
	case "windows":
		info("the datapath service starts on demand - new sessions run the new binary (current ones keep the old until they end)")
		return
	case "darwin":
		// Already root: plug is setuid on macOS, so `plug update` runs with euid 0
		// and can do this itself. No sudo prompt, and nothing that takes a path
		// through another process while we are not looking.
		if os.Geteuid() == 0 {
			if f.Chown(0, 0) == nil && f.Chmod(0o755|os.ModeSetuid) == nil {
				return
			}
		}
		if runSudo("chown", "root:wheel", path) && runSudo("chmod", "u+s", path) {
			return
		}
		info("re-grant the privilege to keep no-sudo runs:  sudo chown root:wheel %q && sudo chmod u+s %q", path, path)
	default:
		if runSudo("setcap", "cap_net_admin,cap_sys_admin,cap_net_bind_service+ep", path) {
			return
		}
		info("re-grant the privilege to keep no-sudo runs:  sudo setcap cap_net_admin,cap_sys_admin,cap_net_bind_service+ep %q", path)
	}
}

// runSudo runs one command under sudo, arguments passed as argv and never as a
// string a shell could re-read. Reports whether it succeeded.
func runSudo(args ...string) bool {
	if !isTTY(os.Stdin) && !isTTY(os.Stderr) {
		return false // nowhere to ask for a password; the caller prints what to run
	}
	info("re-granting the privilege (one sudo)…")
	c := exec.Command("sudo", args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run() == nil
}

// updateTargetWord renders the requested target for the one line printed before
// the agent is asked - "the newest release" reads as an intent, where the bare
// word `tag` would read as a tag literally named that.
func updateTargetWord(want string) string {
	if want == "tag" {
		return "the newest release"
	}
	return "the " + want + " tag"
}
