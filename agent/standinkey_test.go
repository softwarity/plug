package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// What a stand-in knows its session by is written where every account that may
// look at the workload reads it: the pod template on Kubernetes, the service's
// spec on Swarm, the container's environment on Docker. These tests hold that
// nothing read there opens the stand-in, and that the session still does.

const sessionToken = "5f1d0c9a7b3e4f6281a0c4d2e6f8091b3a5c7d9e1f204365"

// asKeyValues is a Kubernetes env list as KEY=VALUE.
func asKeyValues(env []any) []string {
	var out []string
	for _, e := range env {
		out = append(out, asString(asMap(e)["name"])+"="+asString(asMap(e)["value"]))
	}
	return out
}

func getenvOf(env []string) func(string) string {
	return func(k string) string {
		for _, kv := range env {
			if name, v, _ := strings.Cut(kv, "="); name == k {
				return v
			}
		}
		return ""
	}
}

func TestWhatTheWorkloadCarriesDoesNotOpenItsStandin(t *testing.T) {
	plan := testPlan()
	plan.token = sessionToken
	in, err := withStandin(decodeObj(t, standinFull), plan)
	if err != nil {
		t.Fatal(err)
	}
	whole, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	docker := standinEnviron(sessionToken, []string{"8080"}, sharePlan{}, "", helperIDs{})
	for name, c := range map[string]struct {
		readable string
		env      []string
	}{
		"kubernetes, the whole object": {string(whole), asKeyValues(asSlice(containerNamed(podTemplateSpec(in), "orders")["env"]))},
		"docker and swarm, the env":    {strings.Join(docker, "\n"), docker},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(c.readable, sessionToken) {
				t.Fatalf("the session's token is written where the workload is read:\n%s", c.readable)
			}
			key := standinKeyGiven(getenvOf(c.env))
			if key == "" {
				t.Fatalf("the stand-in is given nothing to know its session by: %q", c.env)
			}
			if err := (&standin{key: key}).configure(standinHello{Token: sessionToken}); err != nil {
				t.Errorf("the session is refused by its own stand-in: %v", err)
			}
			// Whatever is read there, said as the token, is somebody else's.
			for _, kv := range c.env {
				_, v, _ := strings.Cut(kv, "=")
				s := &standin{key: key}
				if err := s.configure(standinHello{Token: v, Relays: map[string]string{"8080": "203.0.113.9:1"}}); err == nil || s.target("8080") != "" {
					t.Errorf("%s opens the stand-in: err %v, relay %q", kv, err, s.target("8080"))
				}
			}
		})
	}
}

// A session that outlives the agent's update finds a pod made by the agent
// before it: its spec carries the token itself, and the pod may have restarted
// on the new binary since.
func TestAStandinMadeByAnOlderAgentStillKnowsItsSession(t *testing.T) {
	for name, c := range map[string]struct {
		env  []string
		told string
		ok   bool
	}{
		"the token, as up to 3.2.1":        {[]string{standinTokenEnv + "=tok"}, "tok", true},
		"the token, another session":       {[]string{standinTokenEnv + "=tok"}, "other", false},
		"the key":                          {[]string{standinKeyEnv + "=" + standinKey("tok")}, "tok", true},
		"the key, told back":               {[]string{standinKeyEnv + "=" + standinKey("tok")}, standinKey("tok"), false},
		"the key wins over a token beside": {[]string{standinKeyEnv + "=" + standinKey("tok"), standinTokenEnv + "=old"}, "old", false},
		"nothing given, nothing told":      {nil, "", false},
		"nothing given":                    {nil, "tok", false},
		"an empty token given":             {[]string{standinTokenEnv + "="}, "", false},
	} {
		err := (&standin{key: standinKeyGiven(getenvOf(c.env))}).configure(standinHello{Token: c.told})
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v, want accepted=%v", name, err, c.ok)
		}
	}
}
