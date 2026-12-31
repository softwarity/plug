package agent

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// What the agent asks an engine to list is narrowed by the engine: a verb
// lives within the agent's memory, and the whole of a busy host or of a large
// Swarm was megabytes to decode for the handful of objects a verb looks at.

// filtersOf is the filters of the last request to path in the engine's journal.
func filtersOf(t *testing.T, fe *fakeEngine, path string) map[string][]string {
	t.Helper()
	var last string
	for _, r := range fe.requests() {
		if strings.HasPrefix(r, "GET "+path+"?") || r == "GET "+path {
			last = r
		}
	}
	if last == "" {
		t.Fatalf("no GET %s among %q", path, fe.requests())
	}
	u, err := url.Parse(strings.TrimPrefix(last, "GET "))
	if err != nil {
		t.Fatal(err)
	}
	f := map[string][]string{}
	if raw := u.Query().Get("filters"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			t.Fatalf("%s: %v", last, err)
		}
	}
	return f
}

func TestTheOwnersOfANameAreSoughtOnTheAgentsNetworksOnly(t *testing.T) {
	fe := newFakeEngine(t)
	fe.addContainer("orders", true, nil, map[string][]string{"shop_net": {"orders"}})
	fe.addContainer("gateway", true, nil, map[string][]string{"edge_net": {"api"}, "shop_net": nil})
	for i := range 40 {
		// The rest of the host: none of it can answer for a name of shop_net.
		fe.addContainer(fmt.Sprintf("far-%d", i), true, nil, map[string][]string{"far_net": {"orders", "api"}})
	}

	for name, want := range map[string][]string{"orders": {"orders"}, "api": {"gateway"}, "nobody": nil} {
		owners, err := nameOwners(name, []string{"shop_net", "edge_net"})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, o := range owners {
			got = append(got, o.name)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("owners of %q: %v, want %v", name, got, want)
		}
	}
	if f := filtersOf(t, fe, "/containers/json"); !reflect.DeepEqual(f["network"], []string{"edge_net", "shop_net"}) {
		t.Errorf("the engine was asked for %v, want the containers of the agent's networks", f)
	}

	// An agent on no network shares none: nothing to ask, nobody found.
	before := len(fe.requests())
	if owners, err := nameOwners("orders", nil); err != nil || len(owners) != 0 || len(fe.requests()) != before {
		t.Errorf("with no network: %v, %v, %d request(s)", owners, err, len(fe.requests())-before)
	}
}

func TestTheStandinsOfASwarmAreAskedForByTheirReceipt(t *testing.T) {
	fe := newFakeEngine(t)
	swarmAgent(t, fe)
	receipt, err := json.Marshal(swarmStandinReceipt{Owner: "10.0.0.1:4000", Session: "s1", Names: []string{"orders"}})
	if err != nil {
		t.Fatal(err)
	}
	fe.addService("shop_orders", map[string]string{standinAnn: string(receipt)}, 1, map[string][]string{"shop_net": {"orders"}})
	for i := range 40 {
		fe.addService(fmt.Sprintf("far_%d", i), map[string]string{"team": "far"}, 1, map[string][]string{"far_net": nil})
	}

	held, err := swarmStandins()
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || held[0].name != "shop_orders" || !reflect.DeepEqual(held[0].receipt.Names, []string{"orders"}) {
		t.Errorf("stand-ins found: %+v, want the one of shop_orders", held)
	}
	if f := filtersOf(t, fe, "/services"); !reflect.DeepEqual(f["label"], []string{standinAnn}) {
		t.Errorf("the manager was asked for %v, want the services that carry a receipt", f)
	}
}
