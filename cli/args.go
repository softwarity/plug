package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/softwarity/plug/cli/internal/tunnel"
)

// usage lists the everyday commands only - no implementation talk, and no rarely
// needed ones (down: the background tears itself down - still works, just unlisted).
func usage() string {
	return `plug - run a local command as a member of your cluster.

Usage:
  plug [-p profile] -s <name>:<cluster-port>:<local-port> <command> [args...]
                                       run <command> as a named member of the
                                       cluster - it answers to <name>, and
                                       reaches cluster services by name in return
  plug [-p profile] -c <command> [args...]
                                       run <command> as a pure client of the
                                       cluster - reaches services by name, is
                                       never called back (DB tools, scripts)
  plug [-p profile] {-s …|-c} --dockerrun docker run <image> [args...]
                                       same, but the member is a CONTAINER: your
                                       image joins the cluster unmodified, and
                                       still names itself with -s or declares
                                       itself a client with -c
  plug ls                              list profiles
  plug test [profile]                  check an agent is reachable
  plug doctor [-p profile] [--fix]     health-check everything plug touches
                                       (binaries, resolver, service, clusters),
                                       apply the safe repairs with --fix, and
                                       offer to report problems as an issue
  plug mounts                          list the volumes live sessions have mounted here
  plug mcp                             an MCP server over stdio, for an AI coding
                                       agent: the cluster's names, doctor, a
                                       workload's environment, as tools
` + usageFor("update") + usageFor("keys") + `  plug rn <old> <new>                  rename a profile (alias: mv)
  plug rm <profile>                    remove a profile
  plug version [-p profile]            this launcher's version - or, with a
                                       profile, that cluster agent's version
` + usageFor("versions") + `  plug prune                           delete the cached cores no cluster runs
                                       any more (asks each profile's agent)
  plug uninstall [--purge|--keep-config]
                                       remove plug from this machine. Your profiles
                                       stay unless you say yes when asked, or
                                       --purge; --keep-config keeps them unasked
  plug about                           what plug is, in a few lines

Options:
  A short option takes its value as the next word (-s web:80:3000), a long
  one after an equals sign (--serve=web:80:3000).

  -p, --profile=<name>   use profile ~/.plug/<name>.conf
  -H, --host=<host>      agent host
      --port=<port>      agent SSH port (default 2222)
  -s, --serve=<name>:<cluster-port>:<local-port>
                         publish this process in the cluster as <name>: workloads
                         reaching <name>:<cluster-port> land on 127.0.0.1:<local-port>
                         for this session. The agent creates the name on the fly
                         (Docker socket / Kubernetes RBAC), or you pre-declare it.
                         If a deployed workload already owns the name, it is
                         parked for the session (containers stopped, Swarm
                         service scaled to 0, k8s Service repointed) and
                         restored when the session ends.
                         Repeatable, and the options may come in any order.
                         <local-port> may be a NAME instead of a number - plug
                         then picks a free port for the session and writes it
                         into your command wherever {NAME} appears. Nothing to
                         pin, nothing to collide:
                           plug -s web:8080:PORT npm run dev -- --port={PORT}
  -c, --client           this process only CONSUMES the cluster - nothing to
                         name, no port reserved on the agent. For GUI DB tools
                         (DBeaver, Compass…), one-off scripts, batch consumers.
                         Mutually exclusive with -s.
      --no-env[=A,B]     do NOT give the command the environment of the workload
                         it replaces. By default a -s that takes over a deployed
                         service hands its variables to your command, secrets
                         included, its values winning over the ones your shell
                         had; --no-env alone turns that off, --no-env=A,B keeps
                         your own value for those keys.
      --env-of=<name>    give the command the environment of THAT deployed
                         workload instead: a -c one-off script run with a
                         service's own credentials, or a -s that borrows the
                         variables of the service it talks to rather than of
                         the one it replaces. Same rules: secrets included,
                         its values winning, --no-env=A,B keeping yours.
      --mount=<spec>     mount one of the workload's VOLUMES here, live, read-write,
                         for the session - a Docker volume, a bind, a PVC - through
                         the SMB client your OS already has (nothing to install):
                           --mount=/data                its /data, at /data here
                           --mount=data:/srv/data       its volume "data", at /srv/data
                           --mount=api:data:/srv/data   the volume "data" of "api"
                         Unnamed, the workload is the -s one or the --env-of one.
                         Repeatable. On Windows: a drive letter (--mount=/data:Y:).
                         BY DEFAULT every data volume of the workload a -s takes
                         over (or --env-of names) is mounted without being told:
                         under the session's temp dir, at its cluster path, the
                         variables naming it repointed - the process finds its
                         data where its environment says. --mount is the explicit
                         form, at the exact path, for a process that hard-codes one.
      --no-mount[=/a,/b] bring NOTHING the workload mounts: no volume mounted,
                         no Secret or ConfigMap file served; the
                         variables and arguments naming them keep the pod's
                         paths, for you to provide. --no-mount=/a,/b leaves out
                         what is at or under those cluster paths, files and
                         volumes alike, and brings the rest.
      --no-repoint       leave your command's ARGUMENTS as written. The secret
                         and config files the workload mounts are brought
                         over with its volumes, served LIVE from the cluster
                         (a Secret renewed by cert-manager, a rotated token,
                         arrives as the pod gets it). By
                         default an argument naming one names what was brought
                         instead, as the variables do; one under a volume names
                         the mount:
                           plug -s ui:443:PORT polyglot --port={PORT} \
                             --ssl-cert=/etc/tls/tls.crt
                         runs with the certificate brought from the pod's
                         /etc/tls. The whole argument or the value after the
                         first = of a -option, never a piece of a longer one,
                         never inside sh -c '…' (use the variables there).
                         A pod path written in a FILE is served too, with no
                         file of yours written: a ${NAME:default} or a .env
                         line gets its variable set; a key of a Spring Boot,
                         Quarkus, Micronaut or .NET configuration gets the
                         variable that overrides it; a configuration file
                         your command names (-c conf/nginx.conf) is handed
                         over as a copy with the paths repointed. A path in
                         source code is said, file and line. --no-repoint
                         leaves the files as written too. --dockerrun needs
                         none of it: the container has the files at their
                         cluster path.
      --no-logs          keep your command's output here. By default, while a -s
                         stands in for a deployed workload, what the command
                         writes is ALSO that workload's log: what collects it
                         (OpenTelemetry, Loki, kubectl logs) finds an audit
                         trail written to stdout where production has it. The
                         command then writes to a pipe, as in a container, so
                         some tools leave their colours out; --no-logs gives
                         it the terminal back.
      --dockerrun        put a CONTAINER in the cluster, not a process:
                           plug -p prod -c --dockerrun docker run my-image
                         Prefixing docker with plug alone cannot work: the
                         container is created by the docker daemon, not as a
                         child of plug, so nothing of it goes through the
                         tunnel. This holds the datapath in a sidecar container
                         and runs yours in its network namespace, unmodified.
                         docker run only, in the foreground: a -d on the
                         line is left out, the session ends with plug.
  -h, --help             show this help

  Options may be written in ANY ORDER, and a long one takes its value either way
  (--profile prod or --profile=prod). They all come BEFORE your command; from
  your command on, every word is its own, flags included. Use -- if your own
  command's name starts with a dash.
`
}

// cmdAbout explains the concept in a few lines - the "why", not the plumbing.
func cmdAbout() {
	fmt.Print(`plug runs your local command as a full member of your cluster, in both
directions: cluster service names resolve, and your process is itself reachable
in the cluster under a name - no code change, no proxy config.

Set it up once per cluster (the install grants the privilege plug needs), then:

  plug -s my-app:8080:3000 npm run start:dev

Your process now reaches cluster services by name and answers at my-app:8080.
If a deployed service already owns that name, it is parked for the session and
restored when you stop.
Only consuming the cluster (a DB tool, a one-off script)? plug -c <command>.
Several clusters? Just name one with -p - plug creates the profile on first run:

  plug -p staging -s my-app:8080:3000 npm run start:dev

Docs: ` + docURL(docHome) + `
`)
}

type options struct {
	profile string
	host    string
	port    string
	exposes []string // raw -s values; validated once, re-prefixed on the core exec
	client  bool     // -c/--client: pure consumer - no name, nothing served
	// dockerRun: put a CONTAINER in the cluster instead of a process. A different
	// mode rather than a variation, and explicit rather than detected: see
	// dockerrun.go for why prefixing docker with plug cannot work, and why
	// rewriting somebody's `docker run` without being asked would be worse.
	dockerRun bool
	// noEnv: --no-env was given; noEnvList is what followed it ("" = all).
	noEnv     bool
	noEnvList string
	// envOf: the --env-of name, the workload whose environment the command
	// gets instead of the parked one's.
	envOf string
	// mounts: raw --mount values; validated once, re-prefixed on the core exec
	// like -s (mount.go has the grammar). noMount: --no-mount was given;
	// noMountList is what followed it ("" = all).
	mounts      []string
	noMount     bool
	noMountList string
	// noRepoint: --no-repoint, the command's arguments left as written.
	noRepoint bool
	// noLogs: --no-logs, the command's output stays here.
	noLogs bool
}

// policy is the environment policy the three flags add up to. The one
// contradiction they can express is refused here, before anything connects.
func (o options) policy() envPolicy {
	p, err := envPolicyOf(o.noEnv, o.noEnvList, o.envOf)
	if err != nil {
		fatal("%v", err)
	}
	return p
}

// parseArgs reads plug's own options and hands back everything from the first
// thing that is not one. The options may come in ANY ORDER; only the command has
// to be last, and once it starts, every remaining word is its own.
//
// The shapes are the usual ones (getopt_long's):
//
//   - a short option takes its value as the next word: `-s web:80:3000`.
//   - a long option takes it after an equals sign, `--profile=prod`, which is
//     the form the help and the site show. One whose value is REQUIRED also
//     takes it as the next word, `--profile prod`: nothing is ambiguous there.
//   - a long option whose value is OPTIONAL (--no-env, --no-mount) takes it
//     after the equals sign and nowhere else. Alone, the flag leaves the next
//     word alone. It used to guess: a word that looked like a list was taken
//     for one, so `--no-mount /usr/bin/env node app.js` read as "mount
//     everything but /usr/bin/env" and ran `node app.js` with the volumes it
//     had been told not to bring, and nothing said so.
//   - `--` ends plug's options, for a command whose own name starts with a dash.
//
// An unknown flag is NOT refused, and that is deliberate rather than lazy. It
// stops the parse and goes to the command untouched, which is how a launcher
// carries a flag it has never heard of to a core that has: a launcher is
// installed once and runs cached cores for months, so refusing what it does not
// recognise would freeze the flag surface at whatever it knew on install day.
// TestParseArgsServe states that contract; refusing typos would have broken it,
// and the cost of keeping it is that `plug -c --typo prog` tries to run --typo.
func parseArgs(args []string) (options, []string) {
	var o options
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" { // everything after this belongs to the command
			return o, args[i+1:]
		}
		// A long option may carry its value after an equals sign. Split it here
		// so the switch below sees the same name either way.
		name, inline, glued := arg, "", false
		if strings.HasPrefix(arg, "--") {
			if eq := strings.IndexByte(arg, '='); eq > 0 {
				name, inline, glued = arg[:eq], arg[eq+1:], true
			}
		}
		value := func() string {
			if glued {
				if inline == "" {
					fatal("missing value for %s", name)
				}
				return inline
			}
			return flagValue(args, &i)
		}
		// A value glued to an option that takes none is not ours to judge: some
		// future core may well define it. Fall through and let it travel, on the
		// same reasoning as an unknown flag.
		if glued && !valueOptions[name] {
			return o, args[i:]
		}
		switch name {
		case "-h", "--help":
			fmt.Print(usage())
			os.Exit(0)
		case "-p", "--profile":
			o.profile = value()
		case "-H", "--host":
			o.host = value()
		case "--port":
			o.port = value()
		case "-s", "--serve":
			o.exposes = append(o.exposes, value())
		case "-c", "--client":
			o.client = true
		case "--dockerrun":
			o.dockerRun = true
		case "--no-env":
			o.noEnv = true
			// Optional value: `--no-env` alone, or `--no-env=A,B`.
			if glued {
				o.noEnvList = inline
			} else if i+1 < len(args) {
				if hint := oldListForm(name, args[i+1], looksLikeKeyList); hint != "" {
					fatal("%s", hint)
				}
			}
		case "--env-of":
			o.envOf = value()
		case "--no-repoint":
			o.noRepoint = true
		case "--no-logs":
			o.noLogs = true
		case "--mount":
			o.mounts = append(o.mounts, value())
		case "--no-mount":
			o.noMount = true
			// Optional value: `--no-mount` alone, or `--no-mount=/a,/b`.
			if glued {
				o.noMountList = inline
			} else if i+1 < len(args) {
				if hint := oldListForm(name, args[i+1], looksLikePathList); hint != "" {
					fatal("%s", hint)
				}
			}
		default:
			return o, args[i:]
		}
		i++
	}
	return o, nil
}

// oldListForm recognises the list of --no-env or --no-mount written the way it
// used to be, as a word of its own after the flag, and returns how to write
// it now; "" when the next word is a command, which is all it can be.
//
// The flag alone no longer takes that word, so a line written the old way
// would try to run the list. That fails by itself, but with the name of a
// command nobody typed: this says what happened and what to write. It is
// asked only of a word that cannot be started (a comma in it, a directory, a
// name no PATH holds), so it never decides what a line means: a word that
// can be started is the command, whatever it looks like.
func oldListForm(flag, next string, looksLike func(string) bool) string {
	if !looksLike(next) || runnable(next) {
		return ""
	}
	return fmt.Sprintf("%s takes its list after an equals sign: %s=%s\n"+
		"      Alone, %s leaves the next word alone, and %q is not a command plug can start",
		flag, flag, next, flag, next)
}

// runnable says word names something that can be started: a file at that
// path, or a name the person's PATH holds.
func runnable(word string) bool {
	if strings.ContainsAny(word, "/\\") {
		fi, err := os.Stat(word)
		if err != nil || fi.IsDir() {
			return false
		}
		// A file nobody may execute is not a command either: /etc/hosts after
		// --no-mount is a list written the old way, not something to start.
		// Windows has no such bit: a file there is started by its extension.
		return runtime.GOOS == "windows" || fi.Mode()&0o111 != 0
	}
	if pathNarrowed {
		_, err := lookPathIn(word, userPath)
		return err == nil
	}
	_, err := exec.LookPath(word)
	return err == nil
}

// valueOptions are the long options that take one, which is all the equals form
// has to know: everything else keeps travelling as it was written.
var valueOptions = map[string]bool{
	"--profile": true, "--host": true, "--port": true, "--serve": true, "--env-of": true, "--mount": true,
	"--no-env":   true, // optional value; the case above reads the glued form itself
	"--no-mount": true,
}

func flagValue(args []string, i *int) string {
	if *i+1 >= len(args) {
		fatal("missing value for %s", args[*i])
	}
	*i++
	return args[*i]
}

// serveRequired enforces the invocation shape: a command either joins the
// cluster AS a named member (-s - a running process in a cluster is a service,
// and a service has a name) or declares itself a PURE CLIENT (-c - a GUI DB
// tool, a one-off script: nothing will ever call it, so there is nothing to
// name and no port to reserve on the agent). One or the other, never both,
// never neither. Run before connecting, so a wrong shape fails instantly.
// Subcommands never reach here: main() dispatches ls/test/about/… first.
func serveRequired(exposes []string, client bool) error {
	if client && len(exposes) > 0 {
		return errors.New("-s and -c are mutually exclusive: a process either serves a name in the cluster or is a pure client")
	}
	if !client && len(exposes) == 0 {
		return errors.New("tell plug what this process is to the cluster:\n" +
			"  plug [-p profile] -s <name>:<cluster-port>:<local-port> <command> [args...]   # a service: the cluster can call it by name\n" +
			"  plug [-p profile] -c <command> [args...]                                      # a pure client: DB tools, one-off scripts\n" +
			"-s: a running process in a cluster is a service, and a service has a name - name it,\n" +
			"    even when nothing calls it back yet.\n" +
			"-c: this process only consumes the cluster - nothing to name, no port reserved on the agent.")
	}
	for _, r := range exposes {
		if _, err := parseExpose(r); err != nil {
			return err
		}
	}
	return nil
}

// hasServeFlag reports whether a -s / --serve token appears among the command's
// args - used to give a precise hint when -s was placed after the command.
func hasServeFlag(args []string) bool {
	for _, a := range args {
		if a == "-s" || a == "--serve" || strings.HasPrefix(a, "--serve=") ||
			a == "-c" || a == "--client" {
			return true
		}
	}
	return false
}

// exposeName is the RFC 1035 label both agent backends accept (leading letter,
// so the name is a valid Kubernetes Service too). Mirrored here so a bad -s name
// fails instantly, before connecting, with the same rule the agent enforces.
var exposeName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// parseExpose parses one -s value, <name>:<cluster-port>:<local-port> - the
// reverse direction (see tunnel/expose.go).
func parseExpose(s string) (tunnel.ExposeSpec, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 || parts[0] == "" {
		return tunnel.ExposeSpec{}, fmt.Errorf("-s wants <name>:<cluster-port>:<local-port>, got %q", s)
	}
	if !exposeName.MatchString(parts[0]) {
		return tunnel.ExposeSpec{}, fmt.Errorf("-s %s: %q is not a valid name - a cluster DNS name is a "+
			"lowercase letter then letters, digits or hyphens (max 63), e.g. my-app", s, parts[0])
	}
	// The cluster port is what other workloads dial - it is agreed in advance,
	// so it is always a number.
	if !validPort(parts[1]) {
		return tunnel.ExposeSpec{}, fmt.Errorf("-s %s: %q is not a valid port", s, parts[1])
	}
	// The LOCAL port may instead be NAMED, and plug allocates a free one per
	// session (see portvar.go).
	if validPort(parts[2]) {
		return tunnel.ExposeSpec{Name: parts[0], ClusterPort: parts[1], LocalPort: parts[2]}, nil
	}
	if !portVarName.MatchString(parts[2]) {
		return tunnel.ExposeSpec{}, fmt.Errorf("-s %s: %q is neither a port nor a variable name - "+
			"give a number, or name it to have plug pick a free one (-s %s:%s:PORT, then {PORT} "+
			"in your command)", s, parts[2], parts[0], parts[1])
	}
	return tunnel.ExposeSpec{Name: parts[0], ClusterPort: parts[1], PortVar: parts[2]}, nil
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// attachExposes parses the raw -s values for an in-process core run - the
// grammar here IS this binary's grammar, so failing now is legitimate. (The
// exec path forwards them raw instead: the downloaded core owns the grammar.)
func attachExposes(cfg *config, raw []string) {
	for _, r := range raw {
		spec, err := parseExpose(r)
		if err != nil {
			fatal("%v", err)
		}
		cfg.exposes = append(cfg.exposes, spec)
	}
}

// attachMounts parses the raw --mount values and resolves the workload each
// one belongs to against what is already known: the -s names and --env-of.
// After attachExposes and the policy, since both are what "implied" means.
func attachMounts(cfg *config, raw []string) {
	if len(raw) == 0 {
		return
	}
	var specs []mountSpec
	for _, r := range raw {
		spec, err := parseMount(r)
		if err != nil {
			fatal("%v", err)
		}
		specs = append(specs, spec)
	}
	specs, err := resolveMountNames(specs, cfg.exposes, cfg.envPolicy.from)
	if err != nil {
		fatal("%v", err)
	}
	cfg.mounts = specs
}

// attachMountPolicy is --no-mount's half of the same.
func attachMountPolicy(cfg *config, noMount bool, list string) {
	if noMount {
		cfg.mountPolicy = parseNoMount(list)
	}
}

// leadingFlags is everything a launcher puts at the head of the core's argv.
type leadingFlags struct {
	specs       []tunnel.ExposeSpec
	client      bool
	policy      envPolicy
	mounts      []string // raw --mount values, resolved by attachMounts once exposes are known
	noMount     bool
	noMountList string
	noRepoint   bool
	noLogs      bool
}

// stripLeadingAll pops what a launcher left at the head of the core's argv
// (see encodeCoreArgv): the -s/--serve pairs, -c, --no-env, --env-of and the
// mount flags. An old launcher forwards them there without understanding
// them, and the core, which owns the grammar, strips them back.
func stripLeadingAll(args []string) (leadingFlags, []string, error) {
	var lead leadingFlags
	var specs []tunnel.ExposeSpec
	client := false
	policy := envPolicy{}
	for {
		// A value after an equals sign, as the launcher takes it. For the two
		// options whose value is optional it is the whole of the value: the
		// word that follows is never read, which is what makes this form
		// unambiguous and why a launcher writes it (encodeCoreArgv).
		if len(args) >= 1 {
			if name, val, glued := gluedOption(args[0]); glued {
				switch name {
				case "--no-mount":
					lead.noMount, lead.noMountList = true, val
					args = args[1:]
					continue
				case "--no-env":
					from := policy.from // --env-of may have come first; keep it
					policy = parseNoEnv(val)
					policy.from = from
					args = args[1:]
					continue
				case "--mount", "--env-of", "--serve":
					args = append([]string{name, val}, args[1:]...)
				}
			}
		}
		// Below, the forms with a space. For --no-mount and --no-env that is
		// what a launcher from before the equals form writes, and what one too
		// old to know the flag forwards as typed: the word that follows is a
		// list when it looks like one, which is a guess, kept for them alone.
		switch {
		case len(args) >= 2 && args[0] == "--mount":
			lead.mounts = append(lead.mounts, args[1])
			args = args[2:]
		case len(args) >= 1 && args[0] == "--no-mount":
			lead.noMount = true
			args = args[1:]
			if len(args) >= 1 && looksLikePathList(args[0]) {
				lead.noMountList = args[0]
				args = args[1:]
			}
		case len(args) >= 1 && args[0] == "--no-repoint":
			lead.noRepoint = true
			args = args[1:]
		case len(args) >= 1 && args[0] == "--no-logs":
			lead.noLogs = true
			args = args[1:]
		case len(args) >= 1 && args[0] == "--no-env":
			args = args[1:]
			from := policy.from // --env-of may have come first; keep it
			if len(args) >= 1 && looksLikeKeyList(args[0]) {
				policy = parseNoEnv(args[0])
				args = args[1:]
			} else {
				policy = parseNoEnv("")
			}
			policy.from = from
		case len(args) >= 2 && args[0] == "--env-of":
			policy.from = args[1]
			args = args[2:]
		case len(args) >= 2 && (args[0] == "-s" || args[0] == "--serve"):
			spec, err := parseExpose(args[1])
			if err != nil {
				return leadingFlags{}, nil, err
			}
			specs = append(specs, spec)
			args = args[2:]
		case len(args) >= 1 && (args[0] == "-c" || args[0] == "--client"):
			client = true
			args = args[1:]
		default:
			if policy.off && policy.from != "" {
				// The launcher refuses this before connecting; the core says it
				// too, for an argv that reached it from an older launcher.
				_, err := envPolicyOf(true, "", policy.from)
				return leadingFlags{}, nil, err
			}
			lead.specs, lead.client, lead.policy = specs, client, policy
			return lead, args, nil
		}
	}
}

// gluedOption splits a long option written with its value after an equals
// sign: --name=value. glued is false for anything else.
func gluedOption(arg string) (name, value string, glued bool) {
	if !strings.HasPrefix(arg, "--") {
		return "", "", false
	}
	eq := strings.IndexByte(arg, '=')
	if eq <= 2 {
		return "", "", false
	}
	return arg[:eq], arg[eq+1:], true
}

// looksLikeKeyList tells "A,B" (a --no-env value) from the command that follows
// the flag: variable names, commas, nothing else. A command like `npm` is one
// word with no comma and no upper case, and is left where it is.
func looksLikeKeyList(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == ',':
		default:
			return false
		}
	}
	return true
}
