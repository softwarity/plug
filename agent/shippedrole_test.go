package agent

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// manifestRole reads the rules of the Role the manifest gives the agent:
// resource -> verbs, and the names a rule is limited to.
func manifestRole(t *testing.T) (verbs map[string][]string, names map[string][]string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "deploy", "plug-k8s.yaml"))
	if err != nil {
		t.Fatalf("the manifest the Role is read from: %v", err)
	}
	list := func(line string) []string {
		_, v, _ := strings.Cut(line, ":")
		v = strings.Trim(strings.TrimSpace(v), "[]")
		var out []string
		for _, s := range strings.Split(v, ",") {
			if s = strings.Trim(strings.TrimSpace(s), `"`); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	verbs, names = map[string][]string{}, map[string][]string{}
	for _, doc := range strings.Split(string(b), "\n---") {
		if !strings.Contains(doc, "\nkind: Role\n") || !strings.Contains(doc, "name: plug-serve-names") {
			continue
		}
		var resources, only []string
		for _, line := range strings.Split(doc, "\n") {
			l := strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(l, "#"):
			case strings.HasPrefix(l, "- apiGroups:"):
				resources, only = nil, nil
			case strings.HasPrefix(l, "resources:"):
				resources = list(l)
			case strings.HasPrefix(l, "resourceNames:"):
				only = list(l)
			case strings.HasPrefix(l, "verbs:"):
				for _, r := range resources {
					verbs[r] = append(verbs[r], list(l)...)
					if len(only) > 0 {
						names[r] = only
					}
				}
			}
		}
	}
	if len(verbs) == 0 {
		t.Fatal("no Role named plug-serve-names was read from the manifest")
	}
	return verbs, names
}

// The fake API answers 403 where the shipped Role does, and it is the SHIPPED
// one: the table the fake applies is held here to the manifest, rule for rule.
// A verb added to the code without being granted, or granted in the fake
// without being shipped, fails one of the two. Would have caught: a fake that
// accepted the patch of a pod the Role forbids, with the suite green on a call
// every real cluster refused.
func TestTheFakeAppliesTheShippedRole(t *testing.T) {
	shipped, names := manifestRole(t)
	fake := shippedRole()
	sorted := func(m map[string]bool) []string {
		var out []string
		for v := range m {
			out = append(out, v)
		}
		sort.Strings(out)
		return out
	}
	for res, verbs := range shipped {
		want := append([]string(nil), verbs...)
		sort.Strings(want)
		if got := sorted(fake[res]); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: the manifest grants %v and the fake applies %v", res, want, got)
		}
	}
	for res := range fake {
		if _, granted := shipped[res]; !granted {
			t.Errorf("the fake lets the agent touch %s, which the manifest does not grant", res)
		}
	}
	if got := names["secrets"]; len(got) != 1 || got[0] != k8sRosterSecret {
		t.Errorf("the Secret rule reaches %v, the fake applies it to %q alone", got, k8sRosterSecret)
	}

	// And it is enforced, not only declared.
	fa := newFakeAPIServer(t, "shop", "10.1.0.9")
	fa.add("pods", map[string]any{"metadata": map[string]any{"name": "web-1"}})
	if code, _ := k8sMergePatch("/api/v1/namespaces/shop/pods/web-1", map[string]any{"metadata": map[string]any{"labels": map[string]any{"a": "b"}}}); code != 403 {
		t.Errorf("patching a pod answered %d, the Role grants no patch on pods", code)
	}
	if code, _ := k8sAPI("GET", "/api/v1/namespaces/shop/secrets/another", nil, nil); code != 403 {
		t.Errorf("reading a Secret other than the members' answered %d", code)
	}
	if code, _ := k8sAPI("GET", "/api/v1/namespaces/shop/pods/web-1", nil, nil); code != 200 {
		t.Errorf("reading a pod answered %d, the Role grants it", code)
	}
}
