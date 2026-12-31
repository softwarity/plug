package main

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// plug mcp: the facts plug knows, served to an AI coding agent as tools with
// structured answers. What an agent lacks is not the ability to run
// `plug -s …`, it is knowing what to run and reading what came of it: which
// names the cluster has, who holds one, what doctor says, which variables a
// workload runs with. plug knows all of that and until now answered in prose
// for a person. Nothing here is new on the agent side: every tool is a verb the
// CLI already speaks, or the doctor it already runs.
//
// stdio, the way IDEs launch an MCP server: one process per editor session,
// spoken to over its own stdin/stdout. Nothing listens on a port.

func cmdMCP(args []string) {
	// --reveal is the person's decision, taken where the person configures the
	// server. Asked for in a tool call it would be the model's: an argument is
	// what the model writes, and a mask the reader lifts by asking is no mask.
	reveal := false
	switch {
	case len(args) == 1 && args[0] == "--reveal":
		reveal = true
	case len(args) > 0:
		fatal("usage: plug mcp [--reveal]   (an MCP server over stdio; add it to your editor's MCP config.\n" +
			"       --reveal lets env_of answer secret-looking values in the clear when asked to)")
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "plug", Version: version}, nil)

	mcp.AddTool(s, &mcp.Tool{Name: "list_profiles",
		Description: "The clusters this machine knows: each profile's name, agent address and update policy. A profile is what -p names."},
		func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpProfiles, error) {
			out := mcpProfiles{}
			for _, p := range listProfiles() {
				cfg, err := readProfileSoft(p)
				e := mcpProfile{Name: p}
				if err != nil {
					e.Error = err.Error()
				} else {
					e.Agent = cfg.host + ":" + cfg.port
					e.UpdateMode = cfg.updateMode
					e.HasKey = cfg.key != ""
				}
				out.Profiles = append(out.Profiles, e)
			}
			return nil, out, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "doctor",
		Description: "plug's own diagnosis of this machine and, per profile, of the cluster: privilege, resolver, agent reachability and version, RBAC grants (endpoints, exec), sessions. Each check carries a status (ok, warn, fail), a detail and, when something is wrong, the exact remedy."},
		func(_ context.Context, _ *mcp.CallToolRequest, in mcpDoctorIn) (*mcp.CallToolResult, mcpDoctorOut, error) {
			var checks []check
			add := func(c check) { checks = append(checks, c) }
			doctorLocal(add)
			profiles := listProfiles()
			if in.Profile != "" {
				profiles = []string{in.Profile}
			}
			for _, p := range profiles {
				doctorProfile(p, add)
			}
			out := mcpDoctorOut{}
			for _, c := range checks {
				out.Checks = append(out.Checks, mcpCheck{Area: c.area, Name: c.name, Status: statusWord(c.status), Detail: c.detail, Remedy: c.remedy})
				switch c.status {
				case stFail:
					out.Fails++
				case stWarn:
					out.Warns++
				}
			}
			return nil, out, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "env_of",
		Description: "The environment a deployed workload runs with in the cluster, as plug hands it to a process that takes the workload's place with -s: KEY=VALUE pairs, the container's own plumbing (PATH, KUBERNETES_*) already left out. Values that look like secrets are masked. reveal asks for them in the clear, and is honoured only when the person started this server with `plug mcp --reveal`: the answer's notes say so otherwise."},
		func(_ context.Context, _ *mcp.CallToolRequest, in mcpEnvIn) (*mcp.CallToolResult, mcpEnvOut, error) {
			cfg, err := readProfileSoft(in.Profile)
			if err != nil {
				return nil, mcpEnvOut{}, err
			}
			if err := checkExposeName(in.Name); err != nil {
				return nil, mcpEnvOut{}, err
			}
			tr, err := dialTunnel(cfg)
			if err != nil {
				return nil, mcpEnvOut{}, fmt.Errorf("reach the agent for profile %q: %w", in.Profile, err)
			}
			defer tr.Close()
			reply, err := readWorkloadEnv(tr, in.Name)
			if err != nil {
				return nil, mcpEnvOut{}, err
			}
			if reply.agentErr != "" {
				return nil, mcpEnvOut{}, fmt.Errorf("agent: %s", reply.agentErr)
			}
			out := mcpEnvOut{Name: in.Name, Notes: reply.notes}
			out.Vars, out.Masked = maskedEnv(reply.vars, in.Reveal && reveal)
			if in.Reveal && !reveal && len(out.Masked) > 0 {
				out.Notes = append(out.Notes, "reveal was asked, and the values stay masked: showing them is decided by the person who configures this server, by starting it as `plug mcp --reveal`")
			}
			return nil, out, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "resolve_name",
		Description: "Whether a name exists in the cluster, resolved through the cluster's own DNS by the agent: found or nxdomain. What -s would take over, or what a session would reach."},
		func(_ context.Context, _ *mcp.CallToolRequest, in mcpNameIn) (*mcp.CallToolResult, mcpResolveOut, error) {
			cfg, err := readProfileSoft(in.Profile)
			if err != nil {
				return nil, mcpResolveOut{}, err
			}
			if err := checkExposeName(in.Name); err != nil {
				return nil, mcpResolveOut{}, err
			}
			tr, err := dialTunnel(cfg)
			if err != nil {
				return nil, mcpResolveOut{}, fmt.Errorf("reach the agent for profile %q: %w", in.Profile, err)
			}
			defer tr.Close()
			ans, err := tr.Exec("resolve " + in.Name)
			if err != nil {
				return nil, mcpResolveOut{}, err
			}
			return nil, mcpResolveOut{Name: in.Name, Answer: strings.TrimSpace(ans), Exists: strings.HasPrefix(ans, "found")}, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "agent_info",
		Description: "The agent's own report for a profile: version, backend (docker, docker-swarm, kubernetes), image, and the RBAC grants it probed (endpoints, exec) on Kubernetes."},
		func(_ context.Context, _ *mcp.CallToolRequest, in mcpProfileIn) (*mcp.CallToolResult, mcpInfoOut, error) {
			cfg, err := readProfileSoft(in.Profile)
			if err != nil {
				return nil, mcpInfoOut{}, err
			}
			tr, err := dialTunnel(cfg)
			if err != nil {
				return nil, mcpInfoOut{}, fmt.Errorf("reach the agent for profile %q: %w", in.Profile, err)
			}
			defer tr.Close()
			ans, err := tr.Exec("info")
			if err != nil {
				return nil, mcpInfoOut{}, err
			}
			out := mcpInfoOut{Fields: map[string]string{}}
			for _, f := range strings.Fields(ans) {
				if k, v, ok := strings.Cut(f, "="); ok {
					out.Fields[k] = v
				}
			}
			return nil, out, nil
		})

	if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, "plug mcp:", err)
		os.Exit(1)
	}
}

type mcpProfile struct {
	Name       string `json:"name"`
	Agent      string `json:"agent,omitempty"`
	UpdateMode string `json:"update_mode,omitempty"`
	HasKey     bool   `json:"has_personal_key"`
	Error      string `json:"error,omitempty"`
}
type mcpProfiles struct {
	Profiles []mcpProfile `json:"profiles"`
}
type mcpDoctorIn struct {
	Profile string `json:"profile,omitempty" jsonschema:"only this profile; every profile when empty"`
}
type mcpCheck struct {
	Area   string `json:"area"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Remedy string `json:"remedy,omitempty"`
}
type mcpDoctorOut struct {
	Checks []mcpCheck `json:"checks"`
	Fails  int        `json:"fails"`
	Warns  int        `json:"warns"`
}
type mcpProfileIn struct {
	Profile string `json:"profile" jsonschema:"the profile name, as -p takes it"`
}
type mcpNameIn struct {
	Profile string `json:"profile" jsonschema:"the profile name, as -p takes it"`
	Name    string `json:"name" jsonschema:"a cluster name, single label"`
}
type mcpEnvIn struct {
	Profile string `json:"profile" jsonschema:"the profile name, as -p takes it"`
	Name    string `json:"name" jsonschema:"the deployed workload's name in the cluster"`
	Reveal  bool   `json:"reveal,omitempty" jsonschema:"ask for secret-looking values in the clear; honoured only by a server started with --reveal, masked otherwise"`
}
type mcpEnvOut struct {
	Name   string            `json:"name"`
	Vars   map[string]string `json:"vars"`
	Masked []string          `json:"masked,omitempty"`
	Notes  []string          `json:"notes,omitempty"`
}
type mcpResolveOut struct {
	Name   string `json:"name"`
	Exists bool   `json:"exists"`
	Answer string `json:"answer"`
}
type mcpInfoOut struct {
	Fields map[string]string `json:"fields"`
}

// maskedEnv is a workload's environment as an agent reads it: every variable,
// with what looks like a secret replaced, and the names of those it touched.
// Shown in the clear, nothing is touched.
func maskedEnv(vars []string, clear bool) (map[string]string, []string) {
	out, masked := map[string]string{}, []string(nil)
	for _, kv := range vars {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if !clear {
			if looksSecret(k) && v != "" {
				v = "***"
				masked = append(masked, k)
			} else if hidden, was := secretInValue(v); was {
				v = hidden
				masked = append(masked, k)
			}
		}
		out[k] = v
	}
	return out, masked
}

var (
	jwtShaped = regexp.MustCompile(`^eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*$`)
	// What the issuers themselves print in front of a credential.
	// Long enough to be one: sk-SK is a locale.
	tokenPrefix = regexp.MustCompile(`^(ghp_|gho_|ghu_|ghs_|github_pat_|glpat-|xox[abprs]-|sk-)[A-Za-z0-9_-]{20,}$|^AKIA[0-9A-Z]{16}$`)
)

// secretInValue is the second mask rule, for a secret the variable's name does
// not announce: a URL that carries its password (DATABASE_URL, AMQP_URI), a
// private key, a signed token, a credential with its issuer's prefix. It reads
// the shape and nothing else: a value it does not know comes through.
func secretInValue(v string) (string, bool) {
	switch {
	case urlPassword.MatchString(v):
		// scheme://user:password@host (servedmark.go): the password alone
		// goes, the host and the database an agent is debugging stay readable.
		return urlPassword.ReplaceAllString(v, "$1:***@"), true
	case strings.Contains(v, "-----BEGIN") && strings.Contains(v, "PRIVATE KEY-----"):
		return "***", true
	case jwtShaped.MatchString(v), tokenPrefix.MatchString(v):
		return "***", true
	}
	return v, false
}

// looksSecret is the mask rule: a key that names a password, a token, a key or
// a secret is not shown to an agent by default. It errs on the side of masking;
// showing them is the person's decision (plug mcp --reveal).
func looksSecret(key string) bool {
	k := strings.ToUpper(key)
	for _, m := range []string{"PASSWORD", "PASSWD", "PWD", "PASSPHRASE", "SECRET", "TOKEN", "API_KEY", "APIKEY", "ACCESS_KEY", "PRIVATE_KEY", "CREDENTIAL", "AUTH", "DSN", "CONNECTION_STRING"} {
		if strings.Contains(k, m) {
			return true
		}
	}
	return false
}

// statusWord is the check status as a word an agent can branch on.
func statusWord(s checkStatus) string {
	switch s {
	case stFail:
		return "fail"
	case stWarn:
		return "warn"
	}
	return "ok"
}

// checkExposeName is the -s name rule, applied to what an agent asks about: a
// name that -s would refuse is refused here too, before it reaches the agent.
func checkExposeName(name string) error {
	if !exposeName.MatchString(name) {
		return fmt.Errorf("%q is not a cluster name (a single DNS label: letters, digits, dashes)", name)
	}
	return nil
}
