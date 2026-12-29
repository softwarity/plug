package agent

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// settledGoroutines waits for the goroutine count to stop moving and returns
// it: a count read right after a burst of connections is a count of work in
// progress, not of what was left behind.
func settledGoroutines() int {
	last := runtime.NumGoroutine()
	for i := 0; i < 100; i++ {
		time.Sleep(20 * time.Millisecond)
		now := runtime.NumGoroutine()
		if now == last && i > 5 {
			return now
		}
		last = now
	}
	return last
}

// A connection that is over leaves nothing running. The keepalive used to end
// only on its third miss, two to three periods after the connection it watched:
// with the real period that is a minute and more, and anyone may open and close
// connections to the download account, so they stacked up faster than they
// went (six thousand of them, 157 MiB, measured). The period here is an hour:
// nothing but the end of the connection can end the goroutine. Would have
// caught: `for range t.C` with no way out.
func TestTheKeepaliveEndsWithItsConnection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the agent only ever runs in a Linux container")
	}
	addr := hardeningServer(t, func(s *sshServer) { s.idleEvry = time.Hour })
	before := settledGoroutines()
	const n = 40
	for i := 0; i < n; i++ {
		cl, err := dial(t, addr, downloadUser, ssh.Password(""))
		if err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		cl.Close()
	}
	after := settledGoroutines()
	if left := after - before; left > n/4 {
		t.Fatalf("%d goroutines outlived %d connections that are closed: the keepalive did not end with its connection", left, n)
	}
}

// A flow ends when the client closes its channel, whatever the service at the
// far end does. One that says nothing used to keep its connection open, with a
// goroutine reading it, until the collector happened by: nothing ever closed
// it. The service here never closes; what it sees is its own writes starting
// to fail, which only a closed peer produces. Would have caught: copyBoth
// returning (or not) with neither end closed.
func TestAFlowIsClosedWhenItsChannelIs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the agent only ever runs in a Linux container")
	}
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { silent.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := silent.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	signer, pub := newTestKey(t)
	addr := startServer(t, &standaloneHost{authorized: []ssh.PublicKey{pub}})
	cl, err := dial(t, addr, tunnelUser, ssh.PublicKeys(signer))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	flow, err := cl.Dial("tcp", silent.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	var far net.Conn
	select {
	case far = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the service was never reached")
	}
	t.Cleanup(func() { far.Close() })

	flow.Close() // the client is done with it

	// The first write after the peer closed may still be taken by the kernel;
	// the reset it draws makes a later one fail.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := far.Write([]byte("x")); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the agent still holds the connection to the service open, five seconds after the client closed its channel")
}

// A half-close is not the end of a flow: a client that has sent its request and
// closed its sending side must still get the answer. This is what closing both
// ends on the first EOF would break, and what the fix above must not. The
// service answers only once it has read the request to its end.
func TestAHalfClosedFlowStillCarriesTheAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the agent only ever runs in a Linux container")
	}
	svc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	go func() {
		c, err := svc.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 64)
		var got []byte
		for {
			n, err := c.Read(buf)
			got = append(got, buf[:n]...)
			if err != nil {
				break // the request's end
			}
		}
		time.Sleep(100 * time.Millisecond) // an answer that takes a moment
		fmt.Fprintf(c, "answer to %s", got)
	}()

	signer, pub := newTestKey(t)
	addr := startServer(t, &standaloneHost{authorized: []ssh.PublicKey{pub}})
	cl, err := dial(t, addr, tunnelUser, ssh.PublicKeys(signer))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	flow, err := cl.Dial("tcp", svc.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer flow.Close()
	if _, err := flow.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := flow.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = flow.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	var got []byte
	for {
		n, err := flow.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			break
		}
	}
	if string(got) != "answer to request" {
		t.Fatalf("after a half-close the answer read %q", got)
	}
}

// A bind asked for on a connection that has ended is refused, and leaves no
// port taken. The request is read on its own goroutine: one that arrived as
// the connection died was served after the teardown had released everything,
// and its listener then belonged to nobody. The port, and the name behind it,
// stayed taken until the agent restarted. Would have caught: open recreating
// the map closeAll had just emptied.
func TestNoBindIsAddedToAConnectionThatHasEnded(t *testing.T) {
	f := &forwardSet{srv: &sshServer{}}
	f.closeAll()
	port, err := f.open(ssh.Marshal(bindRequest{Addr: "127.0.0.1", Port: 0}))
	if err == nil {
		f.closeAll()
		t.Fatalf("a bind was added after the teardown, on port %d", port)
	}
	f.mu.Lock()
	held := len(f.lns)
	f.mu.Unlock()
	if held != 0 {
		t.Fatalf("%d listeners left on a connection that has ended", held)
	}
}

// flakyListener refuses its first accepts the way a process short of
// descriptors does, then accepts.
type flakyListener struct {
	net.Listener
	refusals atomic.Int32
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.refusals.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
	}
	return l.Listener.Accept()
}

// One refused accept is not the end of the agent. Serve returned on the first
// error of any kind, which ended every session of every developer because the
// process was, for an instant, out of descriptors. A closed listener still
// ends it. Would have caught: `return err` on any Accept error.
func TestServeRidesOutARefusedAccept(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the agent only ever runs in a Linux container")
	}
	hostSigner, err := hostKeySigner(filepath.Join(t.TempDir(), "host_key"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var notes []string
	srv := &sshServer{
		host: &fakeHost{signer: hostSigner, allowed: map[string]string{}}, hostKey: hostSigner,
		logf: func(f string, a ...any) {
			mu.Lock()
			notes = append(notes, fmt.Sprintf(f, a...))
			mu.Unlock()
		},
		execFor: func(string) []string { return []string{"/bin/sh", "-c", "printf served"} },
	}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &flakyListener{Listener: inner}
	ln.refusals.Store(2)
	ended := make(chan error, 1)
	go func() { ended <- srv.Serve(ln) }()

	cl, err := dial(t, inner.Addr().String(), downloadUser, ssh.Password(""))
	if err != nil {
		t.Fatalf("the server did not come back after two refused accepts: %v", err)
	}
	cl.Close()
	mu.Lock()
	said := len(notes)
	mu.Unlock()
	if said == 0 {
		t.Error("an accept was refused and nothing said so")
	}

	inner.Close()
	select {
	case err := <-ended:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Serve ended on %v, want the listener's own close", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not end when its listener was closed")
	}
}

// A peer that writes its last bytes and closes at once still delivers them: it
// is the ordinary end of an exchange, in both directions. Closing the
// connection on the channel's close ALONE raced the bytes still on their way to
// it, and lost them once in a while, which is why this asks many times: the
// agent's side is the one that must wait for the last byte before it closes.
// Would have caught: c.Close() as soon as the channel's requests ended.
func TestAFlowClosedRightAfterItsLastByteStillDeliversIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the agent only ever runs in a Linux container")
	}
	signer, pub := newTestKey(t)
	addr := startServer(t, &standaloneHost{authorized: []ssh.PublicKey{pub}})
	cl, err := dial(t, addr, tunnelUser, ssh.PublicKeys(signer))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })

	// The reverse direction: the developer's side answers and closes at once.
	ln, err := cl.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 64)
				n, _ := c.Read(buf)
				c.Write(append([]byte("local:"), buf[:n]...))
				c.Close()
			}()
		}
	}()
	// The forward direction: a service that answers and closes at once.
	svc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	go func() {
		for {
			c, err := svc.Accept()
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 64)
				n, _ := c.Read(buf)
				c.Write(append([]byte("cluster:"), buf[:n]...))
				c.Close()
			}()
		}
	}()

	readAll := func(c net.Conn) string {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var got []byte
		buf := make([]byte, 64)
		for {
			n, err := c.Read(buf)
			got = append(got, buf[:n]...)
			if err != nil {
				return string(got)
			}
		}
	}
	back := net.JoinHostPort("127.0.0.1", fmt.Sprint(ln.Addr().(*net.TCPAddr).Port))
	for i := 0; i < 200; i++ {
		c, err := net.DialTimeout("tcp", back, 5*time.Second)
		if err != nil {
			t.Fatalf("exchange %d: %v", i, err)
		}
		c.Write([]byte("hello"))
		got := readAll(c)
		c.Close()
		if got != "local:hello" {
			t.Fatalf("exchange %d back to the developer read %q: the last bytes were lost to the close", i, got)
		}

		f, err := cl.Dial("tcp", svc.Addr().String())
		if err != nil {
			t.Fatalf("exchange %d: %v", i, err)
		}
		f.Write([]byte("hello"))
		got = readAll(f)
		f.Close()
		if got != "cluster:hello" {
			t.Fatalf("exchange %d toward the cluster read %q: the last bytes were lost to the close", i, got)
		}
	}
}
