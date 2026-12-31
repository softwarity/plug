package main

import (
	"bytes"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// A mount across a cut of the run's connection. The share's helper lives in
// the cluster for as long as the session's liveness port answers, and that
// port is a forward on the connection the run holds: when the network blinks,
// the connection comes back on its own, the port is another one, and the
// helper must be asked for again under it with the SAME credential, or the
// agent's sweep reaps it within the minute and the mount dies under the
// command. Where the OS reaches the helper through plug's forward the mount
// itself is not redone, its client reconnects; where it reaches the helper by
// its name (Windows) the share is mounted again on the helper asked for again,
// at the same place. Either way the session says the mount is served again.
//
// Driven over the real transport against an agent that cuts it, in the two
// ways a run holds its connection: since the mounts ride that connection
// instead of one of their own, this is the path a reconnect takes.
func TestAMountIsAskedForAgainWhenTheRunsConnectionComesBack(t *testing.T) {
	for _, shared := range []bool{false, true} {
		how := "the datapath in this process"
		if shared {
			how = "a shared datapath"
		}
		t.Run(how, func(t *testing.T) {
			sandboxHome(t)
			sandboxTemp(t)
			said := followStderr(t)
			smb := installFakeSMB(t)
			autoMounts = map[string]struct {
				dir    string
				mounts []volumeMount
			}{}
			a := newCountingAgent(t, "3.2.0")
			mounts := geoMounts(t, "/data")
			stop := launchWith(t, a, shared, func(cfg *config) { cfg.mounts = mounts })
			stopped := false
			defer func() {
				if !stopped {
					stop()
				}
			}()

			first := a.commands("mount-volume ")
			if len(first) != 1 {
				t.Fatalf("the helper was asked for %d time(s) before the command, want once: %q", len(first), first)
			}
			before := strings.Fields(first[0])
			if len(before) != 5 || before[1] != "geo" || before[2] != "/data" {
				t.Fatalf("the helper was asked for as %q", first[0])
			}
			if made, _, _ := smb.seen(); len(made) != 1 {
				t.Fatalf("%d mount(s) made, want one", len(made))
			}
			conns, _ := a.seen()
			held := conns[sshUser]

			a.cut()

			var again []string
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if again = a.commands("mount-volume "); len(again) >= 2 {
					break
				}
			}
			if len(again) < 2 {
				t.Fatalf("the connection was cut and the helper was never asked for again: %q", again)
			}
			after := strings.Fields(again[len(again)-1])
			if len(after) != 5 || after[1] != "geo" || after[2] != "/data" {
				t.Fatalf("after the cut the helper was asked for as %q", again[len(again)-1])
			}
			if after[3] == before[3] {
				t.Errorf("asked again under the same liveness port %s: the session's port is a new one after a reconnect", after[3])
			}
			if after[4] != before[4] {
				t.Error("asked again with another credential: the mount the OS holds could not reconnect to that helper")
			}
			conns, _ = a.seen()
			if conns[sshUser] != held+1 {
				t.Errorf("%d connection(s) on the tunnel account after the cut, want %d: the run's own, come back, and nothing dialled beside it",
					conns[sshUser], held+1)
			}
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !strings.Contains(said(), "/data of geo: served again after reconnect"); time.Sleep(20 * time.Millisecond) {
			}
			if !strings.Contains(said(), "/data of geo: served again after reconnect") {
				t.Fatalf("the session never said the mount is served again; it said:\n%s", said())
			}
			mounted, at, unmounted := smb.seen()
			byName := !mountUsesForward()
			if byName {
				// The helper asked for again has another name, and the OS holds
				// the share by name: mounted again on it, at the same place.
				if len(mounted) != 2 || len(unmounted) != 1 || unmounted[0] != at[0] || at[1] != at[0] {
					t.Fatalf("held by name, the share was not mounted again in place: mounted at %q, unmounted %q", at, unmounted)
				}
				if mounted[1].host == mounted[0].host || !strings.HasSuffix(mounted[1].host, "-"+after[3]) {
					t.Errorf("mounted again on %q, want the helper asked for under port %s (it was on %q)", mounted[1].host, after[3], mounted[0].host)
				}
				if mounted[1].pass != mounted[0].pass || mounted[1].share != mounted[0].share {
					t.Error("mounted again with another credential or share than the first time")
				}
			} else if len(mounted) != 1 || len(unmounted) != 0 {
				t.Errorf("held through plug's forward, the mount was redone or undone by the reconnect: %d mounted, %d unmounted", len(mounted), len(unmounted))
			}
			undone := len(unmounted)

			stop()
			stopped = true
			_, at, unmounted = smb.seen()
			if len(unmounted) != undone+1 || unmounted[undone] != at[0] {
				t.Errorf("the teardown unmounted %q, want %q once more", unmounted, at[0])
			}
			gone := a.commands("unmount-volume ")
			if len(gone) == 0 {
				t.Fatalf("the teardown did not give the helper back")
			}
			if f := strings.Fields(gone[len(gone)-1]); len(f) != 4 || f[3] != after[3] {
				t.Errorf("the helper was given back as %q, want under the session's current port %s", gone[len(gone)-1], after[3])
			}
		})
	}
}

// followStderr hands a test what is written on stderr while its session
// runs: a session speaks on its own after a reconnect, and the test waits for
// the line instead of for a delay.
func followStderr(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	var mu sync.Mutex
	var buf bytes.Buffer
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		b := make([]byte, 4096)
		for {
			n, err := r.Read(b)
			mu.Lock()
			buf.Write(b[:n])
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		os.Stderr = saved
		w.Close()
		<-drained
		r.Close()
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

// The helper asked for again after a reconnect answers, and what the session
// then does with the mount it holds. Where the OS reaches the helper through
// plug's forward, the mount is left alone. Where it reaches it by NAME
// (Windows: a UNC path carries no port, so there is no forward), the new
// helper's name is not the one the share is mounted under, and the share is
// mounted again on it at the same place. Driven on every OS: the choice rides
// on the mount having a forward, not on the machine the test runs on.
func TestAMountIsServedAgainOnTheHelperAskedForAgain(t *testing.T) {
	was := mountReply{host: "plug-mnt-geo-0a1b2c3d", port: "445", share: "vol", user: "plug-11112222"}
	now := was
	now.host = "plug-mnt-geo-4e5f6a7b"
	cases := []struct {
		name      string
		forward   bool       // the OS reaches the helper through plug's forward
		share     bool       // a workload's share, not one volume
		reply     mountReply // the helper asked for again
		noAnswer  bool       // it never answers
		mountErr  error      // this machine cannot mount it
		notYet    int        // the machine does not find the helper's name for that many tries
		moved     bool       // a later reconnect moved the session's port meanwhile
		ended     bool       // the session is over
		letGo     bool       // the system no longer holds the mount
		remounted bool
		inPlace   bool // mounted again where it was, nothing unmounted first
		undone    bool // unmounted, and not mounted again
		says      string
	}{
		{name: "held by name, another helper", reply: now, remounted: true, says: "[plug] /data of geo: served again after reconnect\n"},
		{name: "held by name, a workload's share", share: true, reply: now, remounted: true, says: "[plug] geo's files and volumes: served again after reconnect\n"},
		{name: "held by name, a name the machine finds at the third try", reply: now, notYet: 2, remounted: true, says: "[plug] /data of geo: served again after reconnect\n"},
		{name: "held by name, the same helper", reply: was, says: "[plug] /data of geo: served again after reconnect\n"},
		{name: "held through plug's forward", forward: true, reply: now, says: "[plug] /data of geo: served again after reconnect\n"},
		{name: "held through plug's forward, let go by the system", forward: true, letGo: true, reply: now, inPlace: true, says: "[plug] /data of geo: served again after reconnect, mounted again at "},
		{name: "held through plug's forward, let go, a workload's share", forward: true, share: true, letGo: true, reply: now, inPlace: true, says: "[plug] geo's files and volumes: served again after reconnect, mounted again at "},
		{name: "held through plug's forward, let go, mounted at the third try", forward: true, letGo: true, reply: now, notYet: 2, inPlace: true, says: "[plug] /data of geo: served again after reconnect, mounted again at "},
		{name: "held through plug's forward, let go, and it cannot be mounted again", forward: true, letGo: true, reply: now, mountErr: errors.New("mount_smbfs: server connection failed"), says: "[plug] WARNING /data of geo: could not be mounted again at "},
		{name: "held by name, the same helper, whatever the mount table says", reply: was, letGo: true, says: "[plug] /data of geo: served again after reconnect\n"},
		{name: "the helper never answers", reply: now, noAnswer: true, says: "[plug] WARNING /data of geo: not served after reconnect: its helper at plug-mnt-geo-4e5f6a7b:445 did not answer"},
		{name: "this machine cannot mount it again", reply: now, mountErr: errors.New("System error 53"), undone: true, says: "[plug] WARNING /data of geo: could not be mounted again at "},
		{name: "a later reconnect moved the port", reply: now, moved: true},
		{name: "the session is over", reply: now, ended: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			savedBudget, savedEvery := mountBackBudget, mountAgainEvery
			mountBackBudget, mountAgainEvery = 300*time.Millisecond, 10*time.Millisecond
			t.Cleanup(func() { mountBackBudget, mountAgainEvery = savedBudget, savedEvery })
			smb := installFakeSMB(t)
			smb.err, smb.failFirst, smb.letGo = c.mountErr, c.notYet, c.letGo
			f := fakeMountSession(nil)
			if c.noAnswer {
				f.dial = func(string) (net.Conn, error) { return nil, errors.New("no route to host") }
			}
			at := t.TempDir()
			m := &liveMount{spec: mountSpec{name: "geo", volume: "/data", path: at}, pass: strings.Repeat("ab", 20), mounted: true, host: was.host}
			if c.share {
				m.spec.volume = workloadShareVolume
			}
			if c.forward {
				fw, err := newMountForward(mountForwardBind, net.JoinHostPort(was.host, was.port), f.DialCluster)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(fw.Close)
				m.fw = fw
			}
			s := &mountSession{tr: f, live: &fakeExposed{port: "40002"}, kick: make(chan struct{}, 1), mounts: []*liveMount{m}}
			port := "40002"
			if c.moved {
				port = "40001"
			}
			s.done.Store(c.ended)
			read := captureStderr(t)
			s.servedAgain(m, c.reply, port)
			said := read()

			mounted, where, unmounted := smb.seen()
			switch {
			case c.remounted:
				if len(unmounted) != 1 || unmounted[0] != at || len(mounted) != 1 || where[0] != at {
					t.Fatalf("not mounted again in place: unmounted %q, mounted at %q, want %q", unmounted, where, at)
				}
				if got := mounted[0]; got.host != now.host || got.share != "vol" || got.user != was.user || got.pass != m.pass || got.local != "" {
					t.Errorf("mounted again as %+v, want the helper asked for again, by its name, with the mount's own credential", got)
				}
				if m.host != now.host {
					t.Errorf("the mount is held as on %q, want %q", m.host, now.host)
				}
			case c.inPlace:
				if len(unmounted) != 0 || len(mounted) != 1 || where[0] != at {
					t.Fatalf("not mounted again where it was: unmounted %q, mounted at %q, want %q and nothing undone", unmounted, where, at)
				}
				if got := mounted[0]; got.local != m.fw.Addr() || got.share != "vol" || got.user != was.user || got.pass != m.pass {
					t.Errorf("mounted again as %+v, want through the mount's own forward %s, with its own credential", got, m.fw.Addr())
				}
				if !strings.Contains(said, at) {
					t.Errorf("said %q, want the path it was mounted at again", said)
				}
			case c.undone:
				if len(unmounted) != 1 || len(mounted) != 0 {
					t.Fatalf("unmounted %q and mounted %d time(s), want the old mapping gone and nothing in its place", unmounted, len(mounted))
				}
				if m.host != was.host {
					t.Errorf("the mount is held as on %q after a mount that failed: the next reconnect would not try again", m.host)
				}
			default:
				if len(unmounted) != 0 || len(mounted) != 0 {
					t.Fatalf("the mount was touched: unmounted %q, mounted %d time(s)", unmounted, len(mounted))
				}
				if m.host != was.host {
					t.Errorf("the mount is held as on %q, want it left on %q", m.host, was.host)
				}
			}
			if c.says == "" {
				if said != "" {
					t.Errorf("said %q, want nothing", said)
				}
			} else if !strings.HasPrefix(said, c.says) || strings.Count(said, "\n") != 1 {
				t.Errorf("said %q, want one line starting %q", said, c.says)
			}
		})
	}
}

// A helper that answers once the session has unmounted: the share is not
// mounted again behind the teardown, where nothing would ever unmount it.
func TestAMountIsNotMadeAgainOnceTheSessionUnmounted(t *testing.T) {
	sandboxHome(t)
	smb := installFakeSMB(t)
	answers := make(chan struct{})
	dialled := make(chan struct{}, 1)
	f := fakeMountSession(nil)
	f.dial = func(string) (net.Conn, error) {
		select {
		case dialled <- struct{}{}:
		default:
		}
		<-answers
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	at := t.TempDir()
	m := &liveMount{spec: mountSpec{name: "geo", volume: "/data", path: at}, pass: strings.Repeat("ab", 20), mounted: true, host: "plug-mnt-geo-0a1b2c3d"}
	s := &mountSession{tr: f, live: &fakeExposed{port: "40002"}, kick: make(chan struct{}, 1), mounts: []*liveMount{m}}
	read := captureStderr(t)
	back := make(chan struct{})
	go func() {
		defer close(back)
		s.servedAgain(m, mountReply{host: "plug-mnt-geo-4e5f6a7b", port: "445", share: "vol", user: "plug-11112222"}, "40002")
	}()
	<-dialled
	s.stop()
	close(answers)
	<-back
	said := read()

	mounted, _, unmounted := smb.seen()
	if len(mounted) != 0 {
		t.Fatalf("mounted again %d time(s) after the teardown", len(mounted))
	}
	if len(unmounted) != 1 || unmounted[0] != at {
		t.Errorf("unmounted %q, want the teardown's %q and nothing else", unmounted, at)
	}
	if strings.Contains(said, "served again") {
		t.Errorf("said the mount is served again after unmounting it: %q", said)
	}
}
