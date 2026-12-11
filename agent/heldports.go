package agent

import (
	"net"
	"strconv"
	"sync"
)

// heldPorts is the ports the remote forwards of this process's sessions hold.
//
// A session is alive while its forward is open, and every sweep asks that of
// every parked name, every minute (sessionLive). Asked by a connection, the
// question reached the developer: the port IS the way in to their process, so
// each check was a client that connected and left without a word, once a
// minute, in their log. The agent that holds the forward needs no connection
// to know it does.
//
// Counted, not a set: one port can be bound on two addresses.
var heldPorts = struct {
	sync.Mutex
	n map[uint32]int
}{n: map[uint32]int{}}

func holdPort(port uint32) {
	heldPorts.Lock()
	heldPorts.n[port]++
	heldPorts.Unlock()
}

func releasePort(port uint32) {
	heldPorts.Lock()
	if heldPorts.n[port] > 1 {
		heldPorts.n[port]--
	} else {
		delete(heldPorts.n, port)
	}
	heldPorts.Unlock()
}

// ownForwardHeld reports whether an owner address names a forward one of THIS
// process's sessions holds: the address is one of this machine's, and the port
// is held. Only a yes is an answer. A no is "not known here": the forward of
// another instance, of this agent before a restart, or a caller in another
// process (a verb runs in a child, which holds nothing), and the question goes
// to the network as it always did.
func ownForwardHeld(owner string) bool {
	host, port, err := net.SplitHostPort(owner)
	if err != nil {
		return false
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return false
	}
	heldPorts.Lock()
	held := heldPorts.n[uint32(p)] > 0
	heldPorts.Unlock()
	return held && isOwnAddress(host)
}

// isOwnAddress reports whether a host is this machine: one of the addresses
// its interfaces carry, as an address or as a name that resolves to one. The
// owner an agent writes down is a pod's address on Kubernetes and a container
// or task name on Docker and Swarm, and both come down to this.
//
// A var so a test can say which hosts are this machine without a resolver.
var isOwnAddress = func(host string) bool {
	own := map[string]bool{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			own[n.IP.String()] = true
		}
	}
	if ip := net.ParseIP(host); ip != nil {
		return own[ip.String()]
	}
	ips, err := net.LookupHost(host)
	if err != nil {
		return false
	}
	for _, ip := range ips {
		if p := net.ParseIP(ip); p != nil && own[p.String()] {
			return true
		}
	}
	return false
}
