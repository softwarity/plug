package agent

import (
	"reflect"
	"strings"
	"testing"
)

// The Swarm reader service (swarmreader.go), against the fake Engine as a
// manager: a workload's secrets are read in a service of the agent's own that
// carries them as declared, on the agent's node, and removed at once; the
// image's ENV and USER fill what a service spec does not carry.

// ordersSecrets is what the workload declares: one secret at a bare target,
// with an owner and a mode, and one at an absolute target.
var ordersSecrets = []map[string]any{
	{"SecretID": "sec-tls", "SecretName": "orders_tls", "File": map[string]any{"Name": "tls.crt", "UID": "65532", "GID": "65532", "Mode": 288}},
	{"SecretID": "sec-ca", "SecretName": "orders_ca", "File": map[string]any{"Name": "/etc/orders/ca.pem", "UID": "0", "GID": "0", "Mode": 292}},
}

// ordersService seeds the workload the agent reads: shop_orders, answering to
// "orders" on the agent's overlay, with the container spec fields given.
func ordersService(fe *fakeEngine, replicas int, spec map[string]any) *fakeService {
	s := fe.addService("shop_orders", nil, replicas, map[string][]string{"shop_net": {"orders"}})
	fe.mu.Lock()
	defer fe.mu.Unlock()
	cs := anyMap(anyMap(fe.findService(s.ID).Spec["TaskTemplate"])["ContainerSpec"])
	for k, v := range roundTrip(spec) {
		cs[k] = v
	}
	return s
}

// The environment of a Swarm service is the spec's variables over the image's
// ENV, as Docker gives it to the task: a task on this node is read as is; a
// parked service (or one running elsewhere) has its image read on this node,
// under the pinned reference Swarm keeps or as repo@digest; an image this node
// does not have leaves the spec alone, and the note says so.
func TestSwarmEnvOfMergesTheImageEnv(t *testing.T) {
	digest := "sha256:" + fakeDigest("example/orders")
	spec := map[string]any{
		"Image": "example/orders:1@" + digest,
		"Env":   []string{"SSL_CERT_FILE=/run/secrets/tls.crt", "ORDERS_MODE=test"},
	}
	imageEnv := []any{"PATH=/bin", "ECHO_TEXT=hello-world", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"}
	run := func(t *testing.T, seed func(fe *fakeEngine, svc *fakeService)) ([]string, []string) {
		fe := newFakeEngine(t)
		self := swarmAgent(t, fe)
		agentIs(t, self)
		svc := ordersService(fe, 1, spec)
		seed(fe, svc)
		old := envNotes
		envNotes = nil
		t.Cleanup(func() { envNotes = old })
		return dockerEnvOf("orders"), envNotes
	}

	t.Run("a task on this node wins", func(t *testing.T) {
		env, notes := run(t, func(fe *fakeEngine, svc *fakeService) {
			c := fe.addContainer("shop_orders.1.task", true, nil, nil)
			fe.addTask(svc.ID, "node-b", "running", "f00d") // elsewhere: this daemon answers 404
			fe.addTask(svc.ID, "node-a", "running", c.ID)
			fe.locked(func() {
				fe.findContainer(c.ID).Env = []string{"FROM_THE_TASK=1"}
				fe.images["example/orders@"+digest] = nil
				fe.imageConf["example/orders@"+digest] = map[string]any{"Env": imageEnv}
			})
		})
		if !reflect.DeepEqual(env, []string{"FROM_THE_TASK=1"}) || len(notes) != 0 {
			t.Errorf("env %v notes %v, want the local task's own", env, notes)
		}
	})
	t.Run("parked: the image read under the spec", func(t *testing.T) {
		env, notes := run(t, func(fe *fakeEngine, _ *fakeService) {
			fe.locked(func() {
				fe.images["example/orders@"+digest] = nil
				fe.imageConf["example/orders@"+digest] = map[string]any{"Env": imageEnv}
			})
		})
		want := []string{"SSL_CERT_FILE=/run/secrets/tls.crt", "ORDERS_MODE=test", "PATH=/bin", "ECHO_TEXT=hello-world"}
		if !reflect.DeepEqual(env, want) || len(notes) != 0 {
			t.Errorf("env %v notes %v, want %v", env, notes, want)
		}
	})
	t.Run("the image is not on this node", func(t *testing.T) {
		env, notes := run(t, func(*fakeEngine, *fakeService) {})
		if !reflect.DeepEqual(env, []string{"SSL_CERT_FILE=/run/secrets/tls.crt", "ORDERS_MODE=test"}) {
			t.Errorf("env %v, want the spec's alone", env)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], "ENV its image declares could not be read") || !strings.Contains(notes[0], "example/orders:1@") {
			t.Errorf("notes %v, want the missing image said", notes)
		}
	})
}

// The daemon's merge: the container's variables first, then the image's
// whose key the container does not set; a key both declare is the
// container's.
func TestMergeEnvContainerOverImage(t *testing.T) {
	got := mergeEnv([]string{"A=1", "B=2", "C=3"}, []string{"B=two", "D=4"})
	if want := []string{"B=two", "D=4", "A=1", "C=3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := mergeEnv(nil, []string{"A=1"}); !reflect.DeepEqual(got, []string{"A=1"}) {
		t.Errorf("no image env: got %v", got)
	}
}

// The mount helper's identity when the workload's process cannot be read (a
// distroless task, a parked service): the spec's User when it declares one,
// which overrides the image's and needs no image read; else the image's USER,
// numeric only; a name, or an image this node lacks, says nothing.
func TestSwarmDeclaredIDsFallsBackToTheImageUser(t *testing.T) {
	fe := newFakeEngine(t)
	fe.setSwarm(true)
	fe.locked(func() {
		fe.images["example/orders:1"] = nil
		fe.imageConf["example/orders:1"] = map[string]any{"User": "65532"}
		fe.images["example/named:1"] = nil
		fe.imageConf["example/named:1"] = map[string]any{"User": "app"}
	})

	if ids := swarmDeclaredIDs(swarmWorkload{image: "example/orders:1"}, ""); !ids.hasUID || ids.uid != 65532 || ids.hasGID {
		t.Errorf("the image's USER must stand in, got %+v", ids)
	}
	before := len(fe.requests())
	if ids := swarmDeclaredIDs(swarmWorkload{user: "1000:1000", image: "example/orders:1"}, ""); ids.uid != 1000 || ids.gid != 1000 || !ids.hasGID {
		t.Errorf("the spec's User wins over the image's, got %+v", ids)
	}
	if ids := swarmDeclaredIDs(swarmWorkload{image: "example/orders:1"}, "Uid:\t1\t1\t1\t1\n"); ids.hasUID {
		t.Errorf("a process that was read needs no image, got %+v", ids)
	}
	if n := len(fe.requests()); n != before {
		t.Errorf("no image read when the spec or the process answers, saw %v", fe.requests()[before:])
	}
	if ids := swarmDeclaredIDs(swarmWorkload{image: "example/named:1"}, ""); ids.hasUID {
		t.Errorf("a user NAME needs the image's passwd and says nothing here, got %+v", ids)
	}
	if ids := swarmDeclaredIDs(swarmWorkload{image: "example/absent:1"}, ""); ids.hasUID {
		t.Errorf("an image this node lacks says nothing, got %+v", ids)
	}
}

// locked runs f with the fake's lock held: seeding its maps from the test
// goroutine races the server's reads otherwise.
func (fe *fakeEngine) locked(f func()) {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	f()
}
