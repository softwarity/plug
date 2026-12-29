//go:build darwin

package tun

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Available reports whether the TUN data path can run on this OS.
func Available() bool { return true }

// defaultTUNName: wireguard-go assigns the next free utunN when given "utun".
const defaultTUNName = "utun"

// One datapath per machine (the global daemon): a single instance slot. The OS
// already auto-assigns the utunN device name.
const maxInstances = 1

func tunNameFor(int) string { return defaultTUNName }

func checkPriv() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("plug --tun needs root (create utun + set routes): run with sudo, or install the plug helper")
	}
	return nil
}

// configure brings the utun up as a point-to-point link, routes the instance's
// /24 into it, and repoints the SYSTEM resolver at dnsIP through the
// SystemConfiguration dynamic store, NOT /etc/resolv.conf, which macOS ignores
// (getaddrinfo resolves via mDNSResponder/SystemConfiguration). We override the
// PRIMARY network service's State:.../DNS ServerAddresses; that resolver is
// non-scoped, so it answers bare single-label cluster names too. The dynamic
// store is volatile (a reboot or network change resets it), the crash-safety we
// want. cleanup restores the captured dict (or removes ours if there was none).
//
// macOS has no mount namespace, so this repoint is global for the session
// (privResolv is empty; the child runs directly). Machine-wide DNS is what the
// PID-at-connect multicluster model uses anyway: one resolver hands out fake
// IPs and the owning cluster is resolved at connect() (see the resolvConf note
// below), proven simultaneously in CI.
//
// The repoint itself, and the watchdog that keeps it in place, live in
// macDNSOverride; this function only sequences them around the route.
func configure(_ any, _ int, ifname, cidr, dnsIP string, up *upstreamDNS, log logfn) ([]string, string, func(), error) {
	for _, cmd := range [][]string{
		{"ifconfig", ifname, "inet", "10.99.99.1", "10.99.99.2", "up"},
		{"route", "-n", "add", "-net", cidr, "-interface", ifname},
	} {
		if err := run(cmd[0], cmd[1:]...); err != nil {
			return nil, "", func() {}, err
		}
	}

	delRoute := func() { _ = run("route", "-n", "delete", "-net", cidr, "-interface", ifname) }

	svc, err := primaryService()
	if err != nil {
		log.f("tun[mac]: no primary network service (%v) - cluster names may not resolve", err)
		return nil, "", delRoute, nil
	}

	o := newMacDNSOverride(svc, dnsIP, up, log)
	upstreams := o.apply()
	// Make mDNSResponder pick up the new resolvers and drop any stale (negative) cache.
	flushDNS()

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		o.watch(stopWatch)
	}()

	cleanup := func() {
		close(stopWatch)
		<-watchDone // never re-assert after the restore below
		o.restore()
		flushDNS()
		delRoute()
	}
	return upstreams, "", cleanup, nil
}

// flushDNS makes mDNSResponder re-read the resolver configuration and drop its
// cache, stale negatives included.
//
// The HUP is sent from here, by pid, and not through killall. killall signals
// the processes whose REAL uid is its caller's, and the shared daemon runs from
// the setuid launcher: root by its effective uid, the user by its real one. So
// `killall -HUP mDNSResponder` from the daemon matched no process at all,
// mDNSResponder belonging to _mdnsresponder, and said nothing, its error
// ignored. Every flush the daemon ever did was that no-op: a name answered
// NXDOMAIN before its cluster's tunnel was up kept failing from the system's
// cache after it was, until something else flushed it. kill(2) checks the
// effective uid, which is root.
func flushDNS() {
	_ = run("dscacheutil", "-flushcache")
	hupProcesses("mDNSResponder")
}

// hupProcesses sends SIGHUP to every process named name.
func hupProcesses(name string) {
	path, ok := helperPath("pgrep")
	if !ok {
		return
	}
	out, err := HelperCommand(path, "-x", name).Output()
	if err != nil {
		return // none running, or no pgrep: nothing to signal
	}
	for _, pid := range parsePIDs(string(out)) {
		_ = syscall.Kill(pid, syscall.SIGHUP)
	}
}

// parsePIDs reads pgrep's output: one pid per line.
func parsePIDs(out string) []int {
	var pids []int
	for _, f := range strings.Fields(out) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
			pids = append(pids, pid)
		}
	}
	return pids
}

// macDNSOverride is plug's hold on the machine's resolver: the three
// dynamic-store keys it writes for the primary service (the service's State:
// and Setup: dicts and the global one), the two files (/etc/resolver/plug and
// /etc/resolv.conf), and what each held before so the teardown can put it back.
// An empty restore script means the key was absent, and absent is what it goes
// back to: configd then recomposes the service's DNS from its own sources, the
// state the machine would be in had plug never run.
//
// Which service is primary is not settled once and for all (see moveTo), so the
// service-bound keys and their restores are fields rather than constants: the
// watchdog re-targets them when the primary changes, and restore() follows
// whatever they name by then.
type macDNSOverride struct {
	dnsIP string
	up    *upstreamDNS
	log   logfn

	svc           string
	dnsKey        string // State:/Network/Service/<svc>/DNS: configd's composition input
	setupKey      string // Setup:/Network/Service/<svc>/DNS: the manual entry, PERSISTENT
	stateRestore  string // rebuilds the State: dict at teardown, "" to remove it
	setupRestore  string // same for Setup:
	globalRestore string // same for State:/Network/Global/DNS, never re-targeted
	resolvSnap    string // snapshotResolv() token for /etc/resolv.conf
}

// globalDNSKey is what the composite default resolver is built from, and what
// configd renders /etc/resolv.conf from. Not service-bound: it stays through a
// primary change.
const globalDNSKey = "State:/Network/Global/DNS"

func newMacDNSOverride(svc, dnsIP string, up *upstreamDNS, log logfn) *macDNSOverride {
	o := &macDNSOverride{dnsIP: dnsIP, up: up, log: log}
	o.target(svc)
	return o
}

// target binds the service-bound keys to svc.
func (o *macDNSOverride) target(svc string) {
	o.svc = svc
	o.dnsKey = "State:/Network/Service/" + svc + "/DNS"
	o.setupKey = "Setup:/Network/Service/" + svc + "/DNS"
}

// dict is the scutil script that makes a DNS dict plug's own: our resolver, and
// a ".plug" search domain.
//
// OURS ALONE. Not the network's search domains with ours appended, and a day
// was lost to the difference. Search domains only ever matter for a BARE
// name, and during a session a bare name is a cluster service: the network's
// `lan` or `corp.example` has no business being tried against it. It is not
// harmless either. mDNSResponder does not always keep the whole list - on a
// machine whose override lands interface-scoped it configured "count: 1",
// the first entry only - so with the network's domain ahead of ours, ours was
// the one dropped, `odb` was never tried as `odb.plug`, and every process
// joining a cluster service by name died on a connect timeout. It had worked
// for weeks on that machine because the box announced no domain then and
// ours was alone: this makes "alone" the rule instead of the luck. Putting
// ours FIRST was tried and rejected: it changed how dotted public names were
// walked and broke them. The network's list is captured for the teardown and
// handed back untouched.
//
// The SearchDomains matter for BARE single-label names: macOS does not send an
// unqualified name to a resolver that has no search domain (it treats it as
// mDNS/.local), so on a network without one, a headless CI runner say,
// "my-service" never reaches us. With "plug" appended, getaddrinfo also tries
// "my-service.plug", which lands here and answerDNS strips back to the bare
// name. Same mechanism as the Windows NRPT suffix.
func (o *macDNSOverride) dict() string {
	return "d.init\nd.add ServerAddresses * " + o.dnsIP + "\nd.add SearchDomains * " + searchSuffix + "\n"
}

// holdsOurs reports whether a dict, as scutil showed it, is exactly plug's: our
// resolver and nothing else. Anything else means configd re-derived it under us.
func (o *macDNSOverride) holdsOurs(shown string) (servers []string, ok bool) {
	_, cur, _ := parseDNSDict(shown)
	return cur, len(cur) == 1 && cur[0] == o.dnsIP
}

// capture reads the dict at key for the teardown and returns its servers. A
// dict already pointing at plug is a previous session's leftover, not the state
// to return to. Restoring it on exit would hand the breakage on; an EMPTY
// restore removes the key instead. See poisonedByPlug. what names the key in
// the log line, "" to say nothing.
func (o *macDNSOverride) capture(key, what string) (restore string, servers []string) {
	restore, servers, _ = readDNSDict(key)
	if poisonedByPlug(servers) {
		if what != "" {
			o.log.f("tun[mac]: %s already pointed at a plug resolver (a previous "+
				"session's leftover) - it will be dropped rather than restored at teardown", what)
		}
		return "", nil
	}
	return restore, servers
}

// follow forwards dotted names to real when the machine's resolvers moved.
// cur is what the system just published on one of our keys, which is the only
// moment the machine's real resolvers are visible on a platform where we
// overwrite them, and we are about to overwrite them again.
func (o *macDNSOverride) follow(cur []string, why string) {
	if real := systemServers(cur, o.dnsIP); len(real) > 0 && !o.up.same(real) {
		o.up.set(real)
		o.log.f("tun[mac]: %s - forwarding dotted names to %v", why, real)
	}
}

// apply takes the resolver over: captures what the primary service, its manual
// entry and the global key hold, writes plug's dict on all three, registers the
// ".plug" scoped resolver file and repoints /etc/resolv.conf. Returns the
// upstreams for dotted names: the service's own servers, or its manual ones.
// The caller flushes the cache afterwards; this never does, so a test can run
// it against a fake store without restarting the machine's resolver.
func (o *macDNSOverride) apply() (upstreams []string) {
	o.stateRestore, upstreams = o.capture(o.dnsKey, "the primary service's DNS")
	// The VPN's own resolvers, for the VPN's own names. Read alongside the
	// primary rather than instead of it: the primary still answers for the rest
	// of the world, and the two must not be confused for each other.
	if scopes := scopedResolvers(o.dnsIP); len(scopes) > 0 {
		o.up.setScoped(scopes)
		for _, sc := range scopes {
			o.log.f("tun[mac]: *.%s resolves through %v (a domain-scoped resolver, kept as the system had it)", sc.domain, sc.addrs)
		}
	}

	// Become the primary resolver AND advertise a ".plug" search domain (see
	// dict). Override ServerAddresses with dnsIP: dotted names still work,
	// answerDNS forwards them to the captured upstream.
	if err := scutilSet(o.dnsKey, o.dict()); err != nil {
		o.log.f("tun[mac]: could not repoint system DNS (%v) - cluster names may not resolve", err)
	}

	// MANUALLY configured DNS servers live in Setup:/Network/Service/<svc>/DNS, and
	// the composite resolver prefers Setup: over State:. So with manual DNS (a very
	// common dev setup) our State: override loses its ServerAddresses and libresolv
	// clients keep querying the user's servers: NXDOMAIN on cluster names. Go's
	// darwin resolver IS libresolv (it ignores both /etc/resolver and resolv.conf),
	// which is why only go clients failed while getaddrinfo languages resolved via
	// /etc/resolver/plug. Repoint Setup: too (restored on teardown; crash net in
	// SaveDNSBackup/RestoreOrphanDNS).
	//
	// A Setup: entry already pointing at plug is a previous session's leftover,
	// and Setup: is PERSISTENT: putting it back at teardown would pin the
	// person's manual DNS to a dead resolver across reboots. Same rule as the
	// State: dict above; an empty restore removes the entry instead.
	var setupServers []string
	o.setupRestore, setupServers = o.capture(o.setupKey, "the service's manual (Setup:) DNS")
	// ALWAYS written, not only when the person had typed servers in by hand -
	// and a day was lost to that condition. With no Setup: entry, configd
	// composes the service's resolver from State: alone, and on a machine in
	// plain DHCP that resolver lands INTERFACE-SCOPED: mDNSResponder then holds
	// 198.18.0.53 as "a server reachable through en0", which it is not, and
	// sends it nothing at all. Every getaddrinfo on the machine waited twenty
	// seconds on a question that was never asked, while dig, which speaks to
	// the address directly, answered in ten milliseconds. The person who had
	// 1.1.1.1 typed in never saw it: their Setup: entry existed, plug repointed
	// it, and configd folded that into the UNSCOPED resolver, which is the one
	// getaddrinfo uses. Deleting those servers to get through a captive portal
	// switched them to the DHCP path and broke every session after. Writing
	// Setup: whether or not it was there before gives DHCP machines - which is
	// nearly all of them - the resolver the hand-configured ones had by luck.
	// Restored on teardown like the rest: an entry we created is removed, one
	// we replaced is put back.
	if err := scutilSet(o.setupKey, o.dict()); err != nil {
		o.log.f("tun[mac]: could not repoint the service's Setup: DNS (%v) - getaddrinfo may not reach plug", err)
	}
	if len(upstreams) == 0 && len(setupServers) > 0 {
		upstreams = setupServers // the manual servers are the real upstream for dotted names
	}

	// Write the GLOBAL DNS key too. On some setups (headless runners at least) the
	// per-service override lands interface-SCOPED, leaving no usable DEFAULT
	// resolver: getaddrinfo then burns a fixed ~5s per single-label lookup (mDNS
	// detour) before falling through to the .plug scoped resolver, measured
	// 5.03s/5.02s on the runners, which is exactly what killed every client with a
	// 5s timeout. Global/DNS is what the composite default resolver is built from;
	// writing it makes plug's DNS answer FIRST (~ms). Volatile like the rest of
	// State:, watched by the watchdog, restored on teardown, crash-netted below.
	//
	// Same leftover trap, and this is the key that actually bit: Global/DNS is
	// what configd renders /etc/resolv.conf from, so a leftover here breaks dig,
	// curl, Node, Go and every static-resolver client machine-wide while
	// getaddrinfo keeps working - the "internet half works" that took a day to see.
	o.globalRestore, _ = o.capture(globalDNSKey, "the global DNS")
	if err := scutilSet(globalDNSKey, o.dict()); err != nil {
		o.log.f("tun[mac]: could not set the global DNS (%v) - single-label lookups may be slow", err)
	}

	// Also register a DOMAIN-scoped resolver for ".plug" via /etc/resolver. When the
	// primary-service override lands INTERFACE-scoped (a headless runner, some VPN
	// setups), macOS won't send a general getaddrinfo query to it, but it DOES use a
	// domain-scoped resolver for a matching name. Paired with the "plug" search domain
	// above, getaddrinfo tries "<name>.plug", which this routes to us; answerDNS strips
	// it. Mirrors the Windows NRPT rule.
	o.writeResolverFile()

	// Also point /etc/resolv.conf at us. getaddrinfo (node/python/java) already
	// resolves via the scoped resolver above, but a program with its OWN resolver,
	// Go's pure-Go resolver, used by CGO_ENABLED=0 static binaries, reads only this
	// file, and would otherwise NXDOMAIN on cluster names against the original
	// upstream. The crash net is in SaveDNSBackup / RestoreOrphanDNS.
	o.resolvSnap = snapshotResolv()
	writeResolv(o.dnsIP)

	// Known limit, accepted: without a usable DEFAULT resolver (headless runners
	// at least), mDNSResponder tries a bare "my-service" over mDNS (.local) FIRST
	// and only falls to the ".plug" search domain after a fixed ~5s (measured
	// 5.02s +/- 0.01 while plug's own DNS answered in 25ms). Fighting that inside
	// mDNSResponder failed three ways (Global/DNS write, resolv.conf, and the
	// AlwaysAppendSearchDomains pref, measured inoperative), so Go children are
	// instead routed to the pure-Go resolver via GODEBUG (see goResolverEnv);
	// getaddrinfo clients absorb the one-time stall with their own retries.
	return upstreams
}

// resolverFileBody is what /etc/resolver/plug must hold.
func (o *macDNSOverride) resolverFileBody() string { return "nameserver " + o.dnsIP + "\n" }

func (o *macDNSOverride) writeResolverFile() {
	_ = os.MkdirAll(filepath.Dir(resolverPath), 0o755)
	_ = os.WriteFile(resolverPath, []byte(o.resolverFileBody()), 0o644)
}

// moveTo hands the old primary service its DNS back and takes the new one over.
//
// WHICH service is primary is not settled once and for all. A laptop that
// wakes, joins another network or drops a corporate VPN gets a NEW primary
// service, and the old one's DNS dict, which is where we faithfully kept
// writing, stops being what resolution consumes. Everything then looks healthy
// from here: the key we watch still holds our IP, so reassert passes and
// nothing is logged, while single-label names quietly go to the DHCP resolver
// and come back NXDOMAIN, machine-wide, until the daemon is restarted.
//
// The Global key is not touched: it is not service-bound, and its restore
// stays what was captured at startup. The on-disk crash net still snapshots
// the service that was primary at startup, so a HARD crash after a move leaves
// the new service pointed at us: `plug doctor` calls that out (a plug resolver
// with no session) and `plug down` clears it.
func (o *macDNSOverride) moveTo(svc string) {
	o.log.f("tun[mac]: the primary network service changed (%s -> %s) - moving the DNS override; "+
		"cluster names resolved through the old one until now", o.svc, svc)
	if o.stateRestore != "" {
		_ = scutilSet(o.dnsKey, o.stateRestore) // hand the old service back
	}
	if o.setupRestore != "" {
		_ = scutilSet(o.setupKey, o.setupRestore)
	} else {
		_ = scutilRemove(o.setupKey)
	}
	o.target(svc)
	// Same rule as at startup: the new primary's dict may be a leftover of ours
	// too, and must not become the restore. Quietly: the move itself was said.
	var servers []string
	o.stateRestore, servers = o.capture(o.dnsKey, "")
	// The new primary's OWN servers, read before we overwrite them: this is the
	// VPN's resolver when a VPN just came up, and the only moment it is visible;
	// a second later this key holds our address. Forwarding kept going to the
	// servers captured at startup, so internal names died the moment the VPN
	// that serves them appeared or went away.
	o.follow(servers, "the new primary's resolver")
	o.setupRestore, _ = o.capture(o.setupKey, "")
	// The keys themselves are written by the reassert that follows, which finds
	// neither holding our dict.
}

// reassert puts plug's dict back on every key or file that lost it. input says
// the Service key was rewritten: configd's composition INPUT only, which does
// not by itself change what resolution consumes. effective says something
// resolution reads (Global, Setup, the files) was replaced, and the cache is
// due a flush.
//
// Re-assert QUIETLY when possible. Flushing the cache + HUPping mDNSResponder
// on every re-assert turned a chatty configd (a locationd Wi-Fi-scan loop
// re-publishing the DHCP lease ~2/min, observed live) into a resolver that
// restarts all day, which intermittently failed UNRELATED lookups
// machine-wide. As long as Global (and Setup) still point at us, what
// resolution consumes never changed, so rewrite the input without touching the
// resolver.
func (o *macDNSOverride) reassert() (input, effective bool) {
	// Everything this tick reads from the store, in one scutil: it runs every
	// three seconds for as long as the daemon lives.
	shown := scutilBatch("show "+o.dnsKey, "show "+globalDNSKey, "show "+o.setupKey, listDNSKeysCmd)
	if cur, ok := o.holdsOurs(shown[0]); !ok {
		// moveTo catches a VPN, which brings its own service. This catches what
		// it cannot: the primary service is STABLE across a Wi-Fi change (one
		// service per hardware port, whatever the SSID), so joining another
		// network moves the resolvers without moving the service. Everything
		// looked healthy (the key we watch holds our IP, nothing is logged)
		// while dotted names kept being forwarded to the resolver of a network
		// this machine had left. configd republishes the DHCP lease on this key
		// ~2/min, so the new one lands within a tick.
		o.follow(cur, "the system nameservers changed")
		_ = scutilSet(o.dnsKey, o.dict())
		input = true
	}
	// A VPN that comes up or goes away mid-session moves its scoped resolver
	// with it, and neither moveTo nor the block above sees that: the primary
	// service does not change and its dict does not either. Re-read the scopes
	// every tick; setScoped is cheap and the table is small.
	o.up.setScoped(scopedResolversIn(parseDNSKeys(shown[3]), o.dnsIP))
	if _, ok := o.holdsOurs(shown[1]); !ok {
		_ = scutilSet(globalDNSKey, o.dict())
		effective = true
	}
	if cur, ok := o.holdsOurs(shown[2]); !ok {
		// Manually configured DNS wins over the DHCP/VPN ones, so when the user
		// retypes them mid-session those are the real upstreams.
		o.follow(cur, "the manually configured nameservers changed")
		_ = scutilSet(o.setupKey, o.dict())
		effective = true
	}
	if b, err := os.ReadFile(resolverPath); err != nil || string(b) != o.resolverFileBody() {
		o.writeResolverFile()
		effective = true
	}
	if b, err := os.ReadFile(resolvConf); err != nil || !strings.Contains(string(b), o.dnsIP) {
		writeResolv(o.dnsIP)
		effective = true
	}
	return input, effective
}

// watch is the watchdog: the State: DNS dict is VOLATILE, configd re-derives it
// on network events (a DHCP lease renewal, a reachability change), silently
// replacing our override while the daemon lives. One overwrite would leave
// every subsequent session without cluster DNS until `plug down`. So re-assert
// the override whenever it goes missing, the DNS sibling of the transport's
// self-heal. A flush is due only when the EFFECTIVE config diverged, and even
// then coalesced through flushGate. Returns when stop closes.
func (o *macDNSOverride) watch(stop <-chan struct{}) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	gate := flushGate{window: 30 * time.Second}
	quiet := newLogLimiter(5 * time.Minute)
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			// Re-resolve the primary every tick, and move (see moveTo).
			if cur, cerr := primaryService(); cerr == nil && cur != o.svc {
				o.moveTo(cur)
				gate.request()
			}
			input, effective := o.reassert()
			if effective {
				gate.request()
			}
			if gate.due(time.Now()) {
				flushDNS()
				o.log.f("tun[mac]: effective DNS config was replaced - re-asserted (cache flushed)")
			} else if (input || effective) && quiet.allow("reassert") {
				o.log.f("tun[mac]: system DNS override was replaced (configd event?) - re-asserted quietly (repeats hidden 5m)")
			}
		}
	}
}

// restore puts everything back: the files, then the three keys, each to what
// it held (or to nothing). The caller flushes the cache afterwards.
//
// A step that fails is said. The machine's resolver is what is at stake, and a
// restore that silently did nothing left it pointing at a resolver that was
// about to go away, with no line anywhere to say which key was still plug's.
func (o *macDNSOverride) restore() {
	restoreResolv(o.resolvSnap)
	_ = os.Remove(resolverPath)
	said := func(key string, err error) {
		if err != nil {
			o.log.f("tun[mac]: WARNING the system DNS key %s could not be put back (%v): run 'plug doctor --fix' if names stop resolving", key, err)
		}
	}
	if o.stateRestore != "" {
		said(o.dnsKey, scutilSet(o.dnsKey, o.stateRestore)) // put the original DNS dict back
	} else {
		said(o.dnsKey, scutilRemove(o.dnsKey)) // there was none: drop ours
	}
	if o.globalRestore != "" {
		said(globalDNSKey, scutilSet(globalDNSKey, o.globalRestore))
	} else {
		said(globalDNSKey, scutilRemove(globalDNSKey)) // configd will recompose it from the services
	}
	if o.setupRestore != "" {
		said(o.setupKey, scutilSet(o.setupKey, o.setupRestore)) // put the manual DNS back
	} else {
		said(o.setupKey, scutilRemove(o.setupKey)) // there was none: leave none, or DHCP would stay overridden by an empty entry
	}
}

// poisonedByPlug reports whether a captured DNS dict already points at a plug
// resolver, which means it is NOT the machine's own state and must not be kept
// as the thing to restore.
//
// The teardown puts back exactly what was captured at startup. That is right
// when what was captured is the machine's, and a trap when it is ours: one
// session that died without its teardown - a kill -9, a lid closed mid-exit -
// leaves 198.18.0.53 in the key, the NEXT session reads that as "what was there
// before", faithfully writes it back on ITS clean exit, and so does every
// session after it. The breakage survives any number of perfectly clean
// teardowns, and nothing plug does on its own ever undoes it. Seen on a laptop
// where every session of a day "broke DNS": every one of them was restoring the
// first one's wreckage.
//
// Any fake-range server disqualifies the dict, not only this instance's own
// address: another cluster's daemon lives in the same range and its leftovers
// are just as much not the machine's.
func poisonedByPlug(servers []string) bool {
	for _, s := range servers {
		if inFakeRange(strings.TrimSpace(s)) {
			return true
		}
	}
	return false
}

// scopedResolvers reads every network service that carries a DOMAIN-SCOPED
// resolver: a VPN's, typically. macOS keeps them out of the primary service on
// purpose, so the machine resolves the VPN's names through the VPN and everything
// else through the ordinary servers - and plug, reading the primary alone, took
// the ordinary servers for everything and broke the VPN's names the moment a
// session started.
//
// OpenVPN Connect publishes under State:/Network/Service/OpenVPNConnect/DNS with
// SupplementalMatchDomains [corp.example]; other clients use their own service name,
// which is why this lists the pattern rather than a known key. A service whose
// ServerAddresses are plug's own is skipped: that is the one we overwrote.
func scopedResolvers(own string) []scopedUpstream {
	return scopedResolversIn(parseDNSKeys(scutilBatch(listDNSKeysCmd)[0]), own)
}

// scopedResolversIn is scopedResolvers over keys already listed, shown in one
// scutil.
func scopedResolversIn(keys []string, own string) []scopedUpstream {
	if len(keys) == 0 {
		return nil
	}
	cmds := make([]string, len(keys))
	for i, k := range keys {
		cmds[i] = "show " + k
	}
	var scopes []scopedUpstream
	for _, shown := range scutilBatch(cmds...) {
		servers, domains := parseScopedDict(shown)
		real := systemServers(servers, own)
		if len(real) == 0 {
			continue
		}
		for _, d := range domains {
			scopes = append(scopes, scopedUpstream{domain: d, addrs: real})
		}
	}
	return scopes
}

// resolvConf is macOS's /etc/resolv.conf. getaddrinfo ignores it (it resolves via
// SystemConfiguration), but a program with its OWN resolver (notably Go's pure-Go
// resolver, used by CGO_ENABLED=0 static binaries, common in clusters) reads only
// this file. Pointing it at plug's DNS is machine-wide, like the scutil override,
// which is what the PID-at-connect multicluster model wants anyway: one resolver
// hands out fake IPs, and the owning cluster is resolved at connect() by process
// ancestry (as on Windows), proven simultaneously in CI.
var resolvConf = "/etc/resolv.conf" // overridable in tests

// resolverPath is the domain-scoped resolver file for ".plug" (see configure).
// A package path rather than a local of configure, because the orphan repair
// has to remove it too: a daemon that died the hard way left it behind, and a
// file under /etc/resolver outlives /var/run, so it was the one leftover that
// neither `plug down` nor a reboot cleared.
var resolverPath = "/etc/resolver/" + searchSuffix // overridable in tests

// flushGate coalesces DNS cache flushes: request() marks one pending, due()
// releases at most one per window. The first request after a quiet period fires
// immediately; a configd storm collapses into one flush per window instead of a
// resolver restart per event.
type flushGate struct {
	window  time.Duration
	last    time.Time
	pending bool
}

func (g *flushGate) request() { g.pending = true }

func (g *flushGate) due(now time.Time) bool {
	if !g.pending || now.Sub(g.last) < g.window {
		return false
	}
	g.pending = false
	g.last = now
	return true
}

// snapshotResolv captures /etc/resolv.conf as a restorable token: "L\n<target>" for
// a symlink (the usual case: it points at /var/run/resolv.conf), "F\n<content>" for
// a regular file, or "N" if absent.
func snapshotResolv() string {
	if target, err := os.Readlink(resolvConf); err == nil {
		return "L\n" + target
	}
	if data, err := os.ReadFile(resolvConf); err == nil {
		return "F\n" + string(data)
	}
	return "N"
}

// writeResolv points /etc/resolv.conf at plug's in-stack DNS with the ".plug" search
// suffix, as a FRESH regular file (replacing any symlink) so configd's own /var/run
// regeneration can't clobber it.
func writeResolv(dnsIP string) {
	_ = os.Remove(resolvConf)
	_ = os.WriteFile(resolvConf,
		[]byte("# plug - cluster DNS\nnameserver "+dnsIP+"\nsearch "+searchSuffix+"\n"),
		0o644)
}

// restoreResolv puts /etc/resolv.conf back from a snapshotResolv() token.
// Also a var, and for the same reason: the orphan recovery replays it first,
// before the two scutil backups, and a test needs to see that it did.
var restoreResolv = func(snap string) {
	_ = os.Remove(resolvConf)
	switch kind, rest, _ := strings.Cut(snap, "\n"); kind {
	case "L":
		_ = os.Symlink(rest, resolvConf)
	case "F":
		_ = os.WriteFile(resolvConf, []byte(rest), 0o644)
	}
}

// persistDNSBackup writes what's needed to restore the original DNS even after a
// kill -9 of the daemon: the primary-service DNS key on the first line, then the
// scutil rebuild script (`restore`). An empty script means the service had no DNS
// dict → restoring means REMOVING our override.
func persistDNSBackup(path, dnsKey, restore string) error {
	return os.WriteFile(path, []byte(dnsKey+"\n"+restore), 0o644)
}

// loadDNSBackup parses a backup file into its key and restore script.
func loadDNSBackup(path string) (dnsKey, restore string, err error) {
	b, e := os.ReadFile(path)
	if e != nil {
		return "", "", e
	}
	dnsKey, restore, _ = strings.Cut(string(b), "\n")
	return dnsKey, restore, nil
}

// restoreDNSBackup replays the backup at path (re-applying the saved DNS dict, or
// removing our override if the service had none), then deletes the backup file.
//
// Only then. The backup is the one record of what the machine's DNS was, and
// it used to be deleted whether or not scutil had taken the restore: a restore
// that failed once could never be tried again, and the next run found nothing
// to put back. A failure leaves the file where the next repair will find it.
func restoreDNSBackup(path string) error {
	dnsKey, restore, err := loadDNSBackup(path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(restore) != "" {
		err = scutilSet(dnsKey, restore)
	} else {
		err = scutilRemove(dnsKey)
	}
	if err != nil {
		return fmt.Errorf("putting back %s: %w", dnsKey, err)
	}
	return os.Remove(path)
}

// SystemResolvers reports the resolvers this machine sends dotted names to when
// NO session is running: the addresses configured on the primary service.
//
// Exported for `plug doctor`, and it is the half CurrentUpstreams cannot give.
// That one reads what the datapath PUBLISHED, so it is empty with no session -
// and "no session" is exactly the moment somebody is stuck in front of a captive
// portal wondering why nothing resolves. During a session this key holds plug's
// own resolver instead, which is why the caller prefers the published upstreams
// and falls back here.
func SystemResolvers() []string {
	svc, err := primaryService()
	if err != nil {
		return nil
	}
	_, servers, _ := readDNSDict("Setup:/Network/Service/" + svc + "/DNS")
	return servers
}

// SaveDNSBackup snapshots the current primary-service DNS into the cluster's
// backup file so a kill -9 of the daemon can be repaired. Call BEFORE the DNS is
// overridden (StartDatapath).
func SaveDNSBackup(key string) error {
	// Snapshot /etc/resolv.conf too: configure() restores it on a clean exit, this
	// is the net for a crashed daemon (restored by RestoreOrphanDNS).
	_ = os.WriteFile(resolvBackupPath(key), []byte(snapshotResolv()), 0o644)
	svc, err := primaryService()
	if err != nil {
		return err
	}
	// The MANUAL DNS dict (Setup:) is PERSISTENT, and configure() ALWAYS writes
	// it, whether or not the person had typed servers in by hand (see there: a
	// DHCP machine needs it too). So the snapshot is always written as well. It
	// used to be taken only when Setup: defined servers, which on a DHCP
	// machine is never: a daemon killed with -9 then left Setup: pointing at a
	// dead resolver, with no backup for the repair to replay and nothing in
	// poisonedKeys looking there, and the breakage survived a reboot. An empty
	// snapshot means there was no entry, and restoring it REMOVES ours. A
	// leftover of ours is not the state to put back either, as in configure.
	setupKey := "Setup:/Network/Service/" + svc + "/DNS"
	setupRestore, setupServers, _ := readDNSDict(setupKey)
	if poisonedByPlug(setupServers) {
		setupRestore = ""
	}
	_ = persistDNSBackup(setupBackupPath(key), setupKey, setupRestore)
	dnsKey := "State:/Network/Service/" + svc + "/DNS"
	restore, _, _ := readDNSDict(dnsKey)
	return persistDNSBackup(backupPath(key), dnsKey, restore)
}

// RestoreOrphanDNS restores a leftover DNS backup (a crashed daemon left the
// system resolver pointed at a dead address) and removes it. No-op if none. Call
// only while holding the leader lock, so any backup present can only be an orphan.
func RestoreOrphanDNS(key string) {
	if b, err := os.ReadFile(resolvBackupPath(key)); err == nil {
		restoreResolv(string(b))
		_ = os.Remove(resolvBackupPath(key))
	}
	// The ".plug" scoped resolver file, whether or not a backup exists: it is
	// only ever ours, it lives under /etc rather than /var/run, and a daemon
	// that died the hard way left it there for getaddrinfo to keep trying.
	_ = os.Remove(resolverPath)
	if _, err := os.Stat(setupBackupPath(key)); err == nil {
		_ = restoreDNSBackup(setupBackupPath(key)) // manual (Setup:) DNS back first
	}
	if _, err := os.Stat(backupPath(key)); err == nil {
		_ = restoreDNSBackup(backupPath(key))
		// Drop our Global/DNS override too: with the service dicts restored,
		// configd recomposes the correct global from them.
		_ = scutilRemove("State:/Network/Global/DNS")
		return
	}
	// No backup, and this is the case that used to be answered with nothing:
	// `plug down` said "no plug daemon running" and left the machine exactly as
	// broken as it found it. The backups live under /var/run, which is a tmpfs,
	// so a reboot with a session open clears them - and a daemon that died the
	// hard way may never have written one. Whether or not there is a snapshot,
	// a Global/DNS pointing into the fake range with no daemon alive is ours and
	// is wrong, and removing it is always safe: configd recomposes the global
	// from the services' own dicts, which is the state before plug ran.
	for _, k := range poisonedKeys() {
		_ = scutilRemove(k)
	}
}

// poisonedKeys lists the dynamic-store DNS keys that point at a plug resolver:
// the global one, the primary service's, and the primary service's MANUAL
// (Setup:) entry. A var so the orphan-repair tests can decide what the machine
// looks like instead of reading the one they run on - which is exactly the
// machine this bug lives on, some days.
var poisonedKeys = func() []string {
	var out []string
	if _, servers, _ := readDNSDict("State:/Network/Global/DNS"); poisonedByPlug(servers) {
		out = append(out, "State:/Network/Global/DNS")
	}
	// The primary service's own dicts too: with no snapshot to put back, dropping
	// ours lets configd repopulate them from DHCP or the VPN. Setup: is the one
	// that matters most here: it is persistent, so a leftover there is the only
	// one a reboot does not clear, and until it was listed here nothing cleared it.
	if svc, err := primaryService(); err == nil {
		for _, k := range []string{"State:/Network/Service/" + svc + "/DNS", "Setup:/Network/Service/" + svc + "/DNS"} {
			if _, servers, _ := readDNSDict(k); poisonedByPlug(servers) {
				out = append(out, k)
			}
		}
	}
	return out
}

// PoisonedViews names the DNS stores that still point at a plug resolver: the
// global key configd renders /etc/resolv.conf from, the primary service's own
// dict, its persistent manual (Setup:) entry, and resolv.conf itself.
//
// Distinct from poisonedKeys: that one returns store keys to REMOVE, this one
// returns words for a person, resolv.conf included. Exported for doctor, which used to read only
// what mDNSResponder composes - the one view that stays clean while the other
// two are broken.
func PoisonedViews() []string {
	var out []string
	if _, servers, _ := readDNSDict("State:/Network/Global/DNS"); poisonedByPlug(servers) {
		out = append(out, "the global DNS key")
	}
	if svc, err := primaryService(); err == nil {
		if _, servers, _ := readDNSDict("State:/Network/Service/" + svc + "/DNS"); poisonedByPlug(servers) {
			out = append(out, "the primary service's DNS")
		}
		if _, servers, _ := readDNSDict("Setup:/Network/Service/" + svc + "/DNS"); poisonedByPlug(servers) {
			out = append(out, "the primary service's manual (Setup:) DNS")
		}
	}
	if b, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "nameserver" && inFakeRange(f[1]) {
				out = append(out, "/etc/resolv.conf")
				break
			}
		}
	}
	return out
}

// ClearDNSBackup drops the backup after a clean shutdown (cleanup already restored the DNS).
func ClearDNSBackup(key string) {
	_ = os.Remove(backupPath(key))
	_ = os.Remove(resolvBackupPath(key))
	_ = os.Remove(setupBackupPath(key))
}
