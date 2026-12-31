package main

// A session that serves a name records itself under ~/.plug/served, so the NEXT
// session - the one the agent refuses because the name is taken - can say WHO
// holds it, and offer to stop it.
//
// The agent is the authority on whether a name is held: it answers from the
// lease, and a lease only refuses while the holder's forward still answers. What
// the agent cannot know is WHICH local process that is - and that is the whole
// problem, because closing an editor takes its terminal panes away without
// killing what ran in them. The holder is then alive, invisible, and reachable
// by no window: the state that reads as a "ghost session".
//
// Best-effort throughout: a session must never fail to start because this could
// not be written.

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func servedDir() string { return filepath.Join(plugDir(), "served") }

// servedRecord is what a session leaves behind about the name it serves.
type servedRecord struct {
	pid  int
	port string // the agent-side port it holds the name on - its identity
	dir  string
	cmd  string
	age  time.Duration
	servedAt
}

// servedAt is where a session serves its name: the cluster it dialed, the
// profile it came from, and each cluster port with the local one it lands on.
// It is what lets plug doctor put a live session under its profile and check
// the name end to end, from the cluster to the process. A record written by an
// older core has none of it, and doctor then lists the session unchecked.
type servedAt struct {
	cluster string // host:port of the agent, as the session dialed it
	profile string // empty for a session started with --host alone
	ports   []servedPort
}

// servedPort is one mapping of the name: what callers in the cluster dial, and
// what the session relays it to on this machine (127.0.0.1, as relayLocal does).
type servedPort struct{ cluster, local string }

// markServed records this process as the one serving name on agentPort, and
// returns the cleanup that forgets it.
//
// The record is the user's file, written while the launcher may hold root: it
// goes through the store every such write goes through (openUserDir), and so
// does its removal. A directory that is not the user's costs the record, said
// once, and not the session: this used to end the run, with the name already
// taken in the cluster.
func markServed(name, agentPort string, cmdArgs []string, at servedAt) func() {
	path := filepath.Join(servedDir(), name) // name is a validated DNS label
	if err := writeServed(path, agentPort, cmdArgs, at); err != nil {
		var foreign *foreignPath
		if errors.As(err, &foreign) {
			info("this session is not recorded under %s, so plug doctor will not list it: %v", servedDir(), err)
		}
		return func() {}
	}
	return func() { _ = removeUserFile(path) }
}

func writeServed(path, agentPort string, cmdArgs []string, at servedAt) error {
	cwd, _ := os.Getwd()
	body := fmt.Sprintf("pid = %d\nport = %s\ndir = %s\ncmd = %s\n",
		os.Getpid(), agentPort, cwd, redactSecrets(strings.Join(cmdArgs, " ")))
	if at.cluster != "" {
		pairs := make([]string, 0, len(at.ports))
		for _, sp := range at.ports {
			pairs = append(pairs, sp.cluster+":"+sp.local)
		}
		body += fmt.Sprintf("cluster = %s\nprofile = %s\nports = %s\n", at.cluster, at.profile, strings.Join(pairs, ","))
	}
	return writeUserFile(path, []byte(body), 0o600)
}

// remarkServed rewrites a live session's record after a re-arm gave its name a
// new agent port. The port is the record's identity (holderIsOurs, and what
// the agent's refusal names), so a record left on the old one stops being
// recognised as the holder: the next session asking for the name would be told
// "somebody else" instead of being offered to stop it. The file's time is the
// session's start, which doctor shows, so it is put back: a reconnect is not a
// new session. The cleanup markServed returned at provisioning removes the same
// file, so the one it returns here is not needed.
func remarkServed(name, agentPort string, cmdArgs []string, at servedAt) {
	path := filepath.Join(servedDir(), name)
	d, err := openUserDir(servedDir(), 0)
	if err != nil {
		_ = writeServed(path, agentPort, cmdArgs, at)
		return
	}
	defer d.Close()
	fi, statErr := d.root.Lstat(name)
	if writeServed(path, agentPort, cmdArgs, at) == nil && statErr == nil {
		_ = d.root.Chtimes(name, fi.ModTime(), fi.ModTime())
	}
}

// The command line is there for a human to recognise the session, and a
// command line can carry a password: `psql postgres://app:s3cret@db/orders`,
// `PGPASSWORD=s3cret psql`. Those stay out of the record, which outlives the
// session's own memory and sits in the user's home with every other file.
var (
	// No slash in the password: one in a URL is written %2F, and without that
	// bound the port of http://host:8080/users/a@b.c read as a password.
	urlPassword = regexp.MustCompile(`(://[^/\s:@]*):[^@/\s]*@`)
	envSecret   = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(PASSWORD|PASSWD|PASS|SECRET|TOKEN)[A-Z0-9_]*)=\S*`)
)

func redactSecrets(cmd string) string {
	cmd = urlPassword.ReplaceAllString(cmd, "$1:***@")
	return envSecret.ReplaceAllString(cmd, "$1=***")
}

// servedHolder reads what this machine recorded about name, or nil when there is
// nothing to say: no record, or a record whose process is gone. A leftover
// record is worse than silence - PIDs get reused, and what we do with this is
// offer to kill it.
func servedHolder(name string) *servedRecord {
	// Read as the user's, on the descriptor: what this record leads to is a
	// SIGTERM sent with the launcher's privilege, so a file somebody else put
	// here (or a symlink to one) must not get to name the PID.
	data, err := readUserOwnedFile(filepath.Join(servedDir(), name))
	if err != nil {
		return nil
	}
	r := &servedRecord{}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k, v = strings.TrimSpace(k), strings.TrimSpace(v); k {
		case "pid":
			r.pid, _ = strconv.Atoi(v)
		case "port":
			r.port = v
		case "dir":
			r.dir = v
		case "cmd":
			r.cmd = v
		case "cluster":
			r.cluster = v
		case "profile":
			r.profile = v
		case "ports":
			r.ports = parseServedPorts(v)
		}
	}
	if r.pid <= 0 || !processAlive(r.pid) {
		return nil
	}
	if fi, serr := os.Stat(filepath.Join(servedDir(), name)); serr == nil {
		r.age = time.Since(fi.ModTime())
	}
	return r
}

// parseServedPorts reads "8080:3000,25:2525" back. A pair that does not read as
// two ports is dropped rather than guessed at: it would only be probed wrong.
func parseServedPorts(v string) []servedPort {
	var out []servedPort
	for _, pair := range strings.Split(v, ",") {
		c, l, ok := strings.Cut(strings.TrimSpace(pair), ":")
		if !ok || !allDigits(c) || !allDigits(l) {
			continue
		}
		out = append(out, servedPort{cluster: c, local: l})
	}
	return out
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// describe renders a record for someone deciding whether to stop it.
func (r *servedRecord) describe() string {
	out := fmt.Sprintf("PID %d, started %s", r.pid, roughAge(r.age))
	if r.dir != "" {
		out += "\n        dir: " + r.dir
	}
	if r.cmd != "" {
		out += "\n        cmd: " + r.cmd
	}
	return out
}

// heldFrom pulls the holder's origin address out of the agent's refusal, when
// the agent wrote one: "(agent port 45000, from 10.1.2.3)". Empty when it did
// not, which an agent older than the origin field simply never does.
func heldFrom(msg string) string {
	const marker = "from "
	i := strings.Index(msg, marker)
	if i < 0 {
		return ""
	}
	rest := msg[i+len(marker):]
	end := strings.IndexFunc(rest, func(c rune) bool { return c == ')' || c == ' ' || c == ',' })
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

// holderVerdict is the one sentence a refused takeover gets about WHO holds the
// name, from what the agent said and what this machine knows. Pure, because it
// was wrong once and the wrong version was confident.
//
//   - a live local record on the same agent port: the holder is a process here,
//     named, with the kill that frees it;
//   - no record, but the agent says the lease came from THIS machine's address:
//     a session of yours that is going away - its local mark is already gone,
//     the agent's lease not yet. Seen in CI between two runs of the same cell,
//     and the message then sent someone looking for a colleague on another
//     machine for their own session in teardown. Wait a few seconds;
//   - anything else: somebody else, somewhere else.
//
// A NAT puts every developer behind one address, so "from here" can also mean
// "from a colleague behind the same NAT"; the verdict says so rather than
// pretending the address settles it.
func holderVerdict(name, refusal string, local *servedRecord, myAddr string) string {
	if local != nil {
		return fmt.Sprintf("%s: agent: %s\n      held on this machine by %s\n"+
			"      Check it is yours, then free the name with:  kill %d", name, refusal, local.describe(), local.pid)
	}
	if from := heldFrom(refusal); from != "" && myAddr != "" && from == myAddr {
		return fmt.Sprintf("%s: agent: %s\n"+
			"      The lease came from this machine's address, and no live session here is recorded for it:\n"+
			"      most likely a session of yours that is still closing (the name frees itself within a\n"+
			"      few seconds; try again), or a colleague behind the same NAT.", name, refusal)
	}
	return fmt.Sprintf("%s: agent: %s\n"+
		"      No session of yours on this machine is recorded for it - the holder is on\n"+
		"      another machine or another account. It frees itself once that session ends.", name, refusal)
}

// heldPortRe pulls the holder's agent port out of the agent's refusal. It is
// what proves a local record IS the holder rather than a leftover naming a
// recycled PID - without it, "stop it?" could point at an innocent process.
func heldPort(msg string) string {
	const marker = "agent port "
	i := strings.Index(msg, marker)
	if i < 0 {
		return ""
	}
	rest := msg[i+len(marker):]
	end := strings.IndexFunc(rest, func(c rune) bool { return c < '0' || c > '9' })
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

// holderIsOurs reports whether the session the agent refused us for is the one
// this machine recorded - the check that makes stopping it safe to OFFER.
//
// Identity is the agent port: the refusal names the port the holder serves on,
// and the record names the port we served on. Equal means it IS that session.
// Without this a stale record - a session killed with -9, never cleaned up -
// would put an innocent process behind the question, since the OS reuses PIDs.
// An agent too old to name a port simply never gets the offer.
func holderIsOurs(r *servedRecord, refusal string) bool {
	return r != nil && r.port != "" && r.port == heldPort(refusal)
}

// askToStop asks whether to stop the holder. No terminal - a script, a CI job,
// a detached run - means no question and no kill: a prompt nobody can answer
// blocks the session for ever, which is far worse than the refusal it replaces.
//
// Being able to OPEN the terminal device is not the test. On Windows, CONIN$
// opens quite happily in a CI job with no console attached, and the read that
// follows never returns - 16 minutes of a Windows e2e leg went that way before
// this was written. Ask the OS whether stdin IS a terminal, which is the real
// question (openTerminal does, for every prompt plug has), and keep a backstop
// deadline for any context neither of us thought of: an unanswered question
// falls back to reporting, never to killing.
//
// askToStop is the var the product calls, askToStopOnTerminal the body: a
// seam, so the test of the takeover can answer the question without a
// terminal. Never reassigned outside tests.
var askToStop = askToStopOnTerminal

func askToStopOnTerminal(r *servedRecord) bool {
	tty, err := openTerminal()
	if err != nil {
		return false
	}
	defer tty.Close()
	fmt.Fprintf(os.Stderr, "[plug] that name is served by another session of yours:\n        %s\n", r.describe())
	fmt.Fprint(os.Stderr, "[plug] stop it and take the name? [Y/n]: ")
	answer := make(chan string, 1)
	go func() {
		line, rerr := bufio.NewReader(tty).ReadString('\n')
		if rerr != nil {
			line = "n"
		}
		answer <- strings.ToLower(strings.TrimSpace(line))
	}()
	select {
	case a := <-answer:
		return a == "" || a == "y" || a == "yes" || a == "o" || a == "oui"
	case <-time.After(askToStopDeadline):
		fmt.Fprintln(os.Stderr, "\n[plug] no answer - leaving that session alone")
		return false
	}
}

// askToStopDeadline is long enough that someone reading the command line before
// deciding is never cut off, and short enough that a context we mistook for
// interactive cannot wedge a session.
const askToStopDeadline = 2 * time.Minute

// The bricks stopHolder is made of, as vars so its ordering can be tested
// without a second process to signal: the account check first, the signal only
// after it, the wait only after the signal. Each default is the real thing.
// Never reassigned outside tests.
var (
	holderOwnedByMe = holderIsMine
	signalHolder    = func(pid int) error {
		p, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		return p.Signal(syscall.SIGTERM)
	}
	holderAlive = processAlive
	// stopHolderTick paces the wait, stopHolderTicks bounds it (10s in all).
	stopHolderTick  = 100 * time.Millisecond
	stopHolderTicks = 100
)

// stopHolder asks the holder to stop and waits for it to let the name go.
//
// SIGTERM, never SIGKILL: plug relays it to the command, then runs its teardown
// - which is what releases the name AND restores whatever the session parked. A
// killed session would leave both behind.
func stopHolder(r *servedRecord) error {
	// The record named a PID and the person said yes to it. Neither proves the
	// process is theirs: PIDs are recycled, and on macOS this signal is sent
	// with euid 0, which reaches any process on the machine. Ask the kernel who
	// owns it before asking it to stop (holderIsMine, per OS).
	if err := holderOwnedByMe(r.pid); err != nil {
		return err
	}
	if err := signalHolder(r.pid); err != nil {
		return err
	}
	// Its teardown has a cluster round-trip to make; wait for the process to go
	// rather than for a fixed delay.
	for i := 0; i < stopHolderTicks; i++ {
		if !holderAlive(r.pid) {
			return nil
		}
		time.Sleep(stopHolderTick)
	}
	return fmt.Errorf("PID %d is still running %s after being asked to stop",
		r.pid, time.Duration(stopHolderTicks)*stopHolderTick)
}

// roughAge renders a duration the way someone reads it off a screen.
func roughAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "moments ago"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh%02dm ago", int(d.Hours()), int(d.Minutes())%60)
	}
}
