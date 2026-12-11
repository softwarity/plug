package agent

import (
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// forwardWithCounter opens a remote forward through a real agent and counts
// every connection that reaches the developer's side of it.
func forwardWithCounter(t *testing.T) (cl *ssh.Client, ln net.Listener, port int, reached *atomic.Int32) {
	t.Helper()
	signer, pub := newTestKey(t)
	addr := startServer(t, &standaloneHost{authorized: []ssh.PublicKey{pub}})
	cl, err := dial(t, addr, tunnelUser, ssh.PublicKeys(signer))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cl.Close() })
	ln, err = cl.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	reached = &atomic.Int32{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			c.Close()
		}
	}()
	return cl, ln, ln.Addr().(*net.TCPAddr).Port, reached
}

// settle gives a connection that was made the time to cross the tunnel.
func settle() { time.Sleep(150 * time.Millisecond) }

// The point of it all: asking whether a session this agent holds is alive
// reaches nobody. Asked by a connection, every check was a client that
// connected to the developer's process and left without a word.
func TestAskingAfterAHeldSessionReachesNobody(t *testing.T) {
	_, _, port, reached := forwardWithCounter(t)
	owner := net.JoinHostPort("127.0.0.1", fmt.Sprint(port))

	for i := 0; i < 5; i++ {
		if !sessionLive(owner) {
			t.Fatalf("the session holds %s and reads as gone", owner)
		}
	}
	if !agentPortLive(fmt.Sprint(port)) {
		t.Fatal("the port is held and reads as free")
	}
	settle()
	if n := reached.Load(); n != 0 {
		t.Fatalf("%d connection(s) reached the developer's side for a question the agent answers itself", n)
	}

	// The forward is still the way in for everybody else.
	c, err := net.Dial("tcp", owner)
	if err != nil {
		t.Fatalf("the forward no longer answers: %v", err)
	}
	c.Close()
	for i := 0; i < 50 && reached.Load() == 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if n := reached.Load(); n != 1 {
		t.Fatalf("a real connection must reach the developer's side once, got %d", n)
	}
}

// A session that ends is gone, however it ends: its port leaves the record
// with the forward, and the question falls back to the network, where nothing
// answers any more.
func TestAHeldSessionThatEndsReadsAsGone(t *testing.T) {
	for name, end := range map[string]func(cl *ssh.Client, ln net.Listener){
		"the connection dies":     func(cl *ssh.Client, _ net.Listener) { cl.Close() },
		"the forward is canceled": func(_ *ssh.Client, ln net.Listener) { ln.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			cl, ln, port, _ := forwardWithCounter(t)
			owner := net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
			if !ownForwardHeld(owner) {
				t.Fatal("an open forward is not in the record")
			}
			end(cl, ln)
			for i := 0; i < 100 && (ownForwardHeld(owner) || sessionLive(owner)); i++ {
				time.Sleep(20 * time.Millisecond)
			}
			if ownForwardHeld(owner) {
				t.Error("the port outlived its forward in the record")
			}
			if sessionLive(owner) {
				t.Error("a session that ended still reads as alive")
			}
		})
	}
}

// Only this machine's own forwards are answered from the record. The same
// port number at another instance's address is that instance's business, and
// is asked on the network as before.
func TestAnotherInstancesAddressIsStillAsked(t *testing.T) {
	_, _, port, reached := forwardWithCounter(t)
	elsewhere := net.JoinHostPort("192.0.2.1", fmt.Sprint(port)) // TEST-NET-1: nobody
	if ownForwardHeld(elsewhere) {
		t.Fatal("a held port number made another instance's address read as this agent's")
	}

	// A sibling whose forward answers reads as alive, by the dial: here a
	// plain listener, which no session of this process holds.
	sibling, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sibling.Close()
	if ownForwardHeld(sibling.Addr().String()) {
		t.Fatal("a port no session holds is in the record")
	}
	if !sessionLive(sibling.Addr().String()) {
		t.Fatal("an owner that answers on the network must read as alive")
	}
	settle()
	if n := reached.Load(); n != 0 {
		t.Fatalf("%d connection(s) reached the held session", n)
	}
}

// The owner an agent writes is an address on Kubernetes and a container or
// task name on Docker and Swarm: both are this machine when they come down to
// one of its addresses.
func TestOwnAddress(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1":            true,
		"::1":                  true,
		"localhost":            true,
		"192.0.2.1":            false,
		"":                     false,
		"no-such-host.invalid": false,
	} {
		if host == "::1" {
			if l, err := net.Listen("tcp", "[::1]:0"); err != nil {
				continue // no IPv6 loopback here
			} else {
				l.Close()
			}
		}
		if got := isOwnAddress(host); got != want {
			t.Errorf("isOwnAddress(%q) = %v, want %v", host, got, want)
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !isOwnAddress(n.IP.String()) {
			t.Errorf("%s is on an interface of this machine and reads as another's", n.IP)
		}
	}
}

// The owner as it is written down: a name on Docker and Swarm, an address on
// Kubernetes, and nothing readable when the receipt is damaged.
func TestOwnForwardHeld(t *testing.T) {
	was := isOwnAddress
	isOwnAddress = func(h string) bool { return h == "agent-1" || h == "10.42.0.100" }
	t.Cleanup(func() { isOwnAddress = was })
	holdPort(37863)
	t.Cleanup(func() { releasePort(37863) })

	for owner, want := range map[string]bool{
		"10.42.0.100:37863": true,  // a pod's address
		"agent-1:37863":     true,  // a container's name
		"agent-2:37863":     false, // a sibling holding the same number
		"10.42.0.100:37864": false, // this agent, a port no session holds
		"10.42.0.100":       false,
		"10.42.0.100:http":  false,
		"10.42.0.100:99999": false,
		"":                  false,
	} {
		if got := ownForwardHeld(owner); got != want {
			t.Errorf("ownForwardHeld(%q) = %v, want %v", owner, got, want)
		}
	}
}

// One port bound on two addresses stays held until both are released.
func TestHeldPortsAreCounted(t *testing.T) {
	was := isOwnAddress
	isOwnAddress = func(string) bool { return true }
	t.Cleanup(func() { isOwnAddress = was })
	const owner = "agent:41000"
	holdPort(41000)
	holdPort(41000)
	releasePort(41000)
	if !ownForwardHeld(owner) {
		t.Fatal("released once of two, the port must still be held")
	}
	releasePort(41000)
	if ownForwardHeld(owner) {
		t.Fatal("released twice of two, the port is free")
	}
	releasePort(41000) // once too many changes nothing
	holdPort(41000)
	if !ownForwardHeld(owner) {
		t.Fatal("an extra release must not owe one")
	}
	releasePort(41000)
}
