package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// The user's container: plug's two flags right after `run`, then the
// projection, then what the user wrote. Without docker's options to read the
// line by, it goes through as written, word for word.
func TestDockerRunCmdSplicesWithoutTouchingTheUsersLine(t *testing.T) {
	user := []string{"docker", "run", "--rm", "-e", "A=1", "my-image", "sh", "-c", "echo run --network hi"}
	line, err := readDockerRun(user, nil)
	if err != nil {
		t.Fatalf("a plain `docker run` was refused: %v", err)
	}
	got := dockerRunCmd(line, "plug-net-abc", "/tmp/x/resolv.conf", nil)
	want := []string{
		"docker", "run",
		"--network", "container:plug-net-abc",
		"-v", "/tmp/x/resolv.conf:/etc/resolv.conf:ro",
		"--rm", "-e", "A=1", "my-image", "sh", "-c", "echo run --network hi",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

// The user's own words can contain anything, including the words we splice. The
// case above ends with `echo run --network hi` for that reason: a splice that
// searched for "run" or "--network" instead of taking the second position would
// pass the table above and corrupt this line.
func TestDockerRunCmdRefusesEverythingItCannotHonour(t *testing.T) {
	for _, c := range []struct {
		why  string
		args []string
	}{
		{"compose builds its containers from a file, not from this line", []string{"docker", "compose", "up"}},
		{"create then start is two commands, and the network is set on the first", []string{"docker", "create", "my-image"}},
		{"another engine entirely", []string{"podman", "run", "my-image"}},
		{"docker with no verb", []string{"docker"}},
		{"nothing at all", nil},
		{"a bare command, which is what plug runs WITHOUT this flag", []string{"npm", "run", "dev"}},
	} {
		if _, err := readDockerRun(c.args, testDockerRunOptions(t)); err == nil {
			t.Errorf("%q was accepted; it must be refused: %s", c.args, c.why)
		} else if !strings.Contains(err.Error(), "docker run") {
			t.Errorf("the refusal for %q does not say what IS accepted: %v", c.args, err)
		}
	}
}

// What the reading of the line let through reaches docker, which refuses it in
// its words, about flags plug added. These translate it; a message that no
// longer matches means the translation silently stops happening, and the user is
// left with "conflicting options" and no idea which options.
func TestDockerRefusalsAreTranslated(t *testing.T) {
	for _, c := range []struct{ what, stderr, mustSay string }{
		{"a --dns of their own",
			"docker: Error response from daemon: conflicting options: dns and the network mode",
			"--dns"},
		{"a --network of their own",
			"docker: Error response from daemon: conflicting options: container type network can't be used with links. This would result in undefined behavior",
			"--network"},
		{"a published port, on a line read without docker's options",
			"docker: Error response from daemon: conflicting options: port publishing and the container type network mode",
			"Drop it"},
	} {
		if got := explainDockerRefusal(c.stderr); !strings.Contains(got, c.mustSay) {
			t.Errorf("%s: plug added nothing useful to docker's %q, said %q", c.what, c.stderr, got)
		}
	}
	if got := explainDockerRefusal("my-image: command not found"); got != "" {
		t.Errorf("a failure that is the container's own must not be explained as plug's: %q", got)
	}
}

// The default image is this build's version, which for anything but a release
// was never pushed anywhere. The override is what makes the flag testable at all
// before a release, so it must actually win.
func TestTheSidecarImageCanBeOverridden(t *testing.T) {
	t.Setenv("PLUG_DOCKER_IMAGE", "")
	if got := dockerSidecarImage(); !strings.HasSuffix(got, version) {
		t.Errorf("the default image is %q, which does not name this build (%s)", got, version)
	}
	t.Setenv("PLUG_DOCKER_IMAGE", "localhost:5000/plug:wip")
	if got := dockerSidecarImage(); got != "localhost:5000/plug:wip" {
		t.Errorf("PLUG_DOCKER_IMAGE was ignored: %q", got)
	}
	_ = os.Unsetenv("PLUG_DOCKER_IMAGE")
}

// The sidecar must run the client of the SAME flavour as the launcher starting
// it, and nothing in the code says so out loud: it works because the flavour is
// part of the version string and the image tag is built from that string. A
// hosted cluster checks a personal key that the standalone client does not even
// have a verb to create (see flavour.go), so getting this wrong would fail at
// authentication, one container away from anything that mentions flavours.
func TestTheSidecarFollowsTheLauncherFlavour(t *testing.T) {
	saved := version
	defer func() { version = saved }()
	t.Setenv("PLUG_DOCKER_IMAGE", "")

	for _, c := range []struct{ version, want string }{
		{"2.13.2", "softwarity/plug:2.13.2"},
		{"2.13.2-hosted", "softwarity/plug:2.13.2-hosted"},
		{"dev+abc1234-hosted", "softwarity/plug:dev+abc1234-hosted"},
	} {
		version = c.version
		if got := dockerSidecarImage(); got != c.want {
			t.Errorf("a launcher stamped %q would pull %q, want %q", c.version, got, c.want)
		}
	}
}

// The profile key is the one piece of the caller's identity that crosses into
// the sidecar, and this branch had never executed anywhere. A standalone cluster
// checks no personal key - flavour.go keeps keygen to the hosted build - so
// cfg.key is empty on every cluster this repository can stand up, e2e included.
// It was written, compiled and shipped without ever running.
//
// This asserts the argv, which is the half that lives here: the key is mounted
// read-only and named to the core by path. Whether a container then authenticates
// with it against a gateway is the gateway's integration to test, and saying so
// is more honest than a green tick that would not have covered it.
func TestTheProfileKeyReachesTheSidecar(t *testing.T) {
	withKey := sidecarArgs(config{host: "h", port: "2222", key: "/home/dev/.plug/prod.key"},
		nil, []string{"-c"}, "amd64", "plug-net-abc", "img", testOwner)
	joined := strings.Join(withKey, " ")

	if !strings.Contains(joined, "-v /home/dev/.plug/prod.key:/plug/key:ro") {
		t.Errorf("the profile key is not mounted into the sidecar: %q", joined)
	}
	if !strings.Contains(joined, "-e PLUG_CORE_KEY=/plug/key") {
		t.Errorf("the core in the sidecar is never told where the key is: %q", joined)
	}
	if !strings.Contains(joined, ":ro") {
		t.Errorf("the key is mounted writable: %q", joined)
	}

	// And no phantom mount when the profile has none: every cluster without a
	// gateway is in this case, and an empty -v would fail the run outright.
	none := strings.Join(sidecarArgs(config{host: "h", port: "2222"}, nil, []string{"-c"}, "amd64", "n", "img", testOwner), " ")
	if strings.Contains(none, "/plug/key") || strings.Contains(none, "PLUG_CORE_KEY") {
		t.Errorf("a profile with no key still produced a mount: %q", none)
	}
}

// testOwner stands for the session starting a sidecar in the argv tests.
var testOwner = sidecarOwner{cluster: "0123456789abcdef", pid: 4242, host: "dev-box"}

// Two sessions towards the same cluster, on the same machine, must never share
// a sidecar name. The name used to be the cluster hash alone, and the cleanup
// that kept `docker run --name` from clashing was a `docker rm -f` of it: the
// second --dockerrun removed the first one's sidecar, which was its network.
func TestSidecarNamesAreUniquePerSession(t *testing.T) {
	a := sidecarOwner{cluster: "0123456789abcdef", pid: 100, host: "dev-box"}
	b := sidecarOwner{cluster: "0123456789abcdef", pid: 101, host: "dev-box"}
	if a.name() == b.name() {
		t.Fatalf("two sessions on one cluster got the same sidecar name %q", a.name())
	}
	if !strings.HasPrefix(a.name(), "plug-net-0123456789abcdef") {
		t.Errorf("the name no longer says which cluster: %q", a.name())
	}
	if !strings.HasSuffix(a.name(), "-100") {
		t.Errorf("the name no longer says whose it is: %q", a.name())
	}
	// And the user's container joins THAT name, so the two are spliced from the
	// same value: a mismatch here is a container in the wrong network.
	full := dockerRunCmd(dockerRunLine{user: []string{"img"}}, a.name(), "/r", nil)
	if !strings.Contains(strings.Join(full, " "), "--network container:"+a.name()) {
		t.Errorf("the user's container does not join the sidecar by its name: %q", full)
	}
}

// The labels are what the next session's cleanup reads to tell a leftover from
// a live session. Without them the decision falls back to the name, and the
// name was the whole problem.
func TestSidecarCarriesItsOwnerAsLabels(t *testing.T) {
	got := strings.Join(sidecarArgs(config{host: "h", port: "2222"}, nil, nil, "amd64", testOwner.name(), "img", testOwner), " ")
	for _, want := range []string{
		"--label plug.cluster=0123456789abcdef",
		"--label plug.owner.pid=4242",
		"--label plug.owner.host=dev-box",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the sidecar is missing %q:\n  %s", want, got)
		}
	}
	// The cleanup lists by the same labels it writes, or it never finds anything.
	filters := strings.Join(testOwner.filters(), " ")
	for _, want := range []string{"label=plug.cluster=0123456789abcdef", "label=plug.owner.host=dev-box"} {
		if !strings.Contains(filters, want) {
			t.Errorf("the listing does not select on %q: %s", want, filters)
		}
	}
}

// The decision that costs another session its network if it is wrong: of the
// sidecars of this cluster, only those whose owner is gone are leftovers. A live
// owner is left alone whatever its name; this process's own PID is a previous
// life of the PID and so stale; a line docker could not label is nobody's.
func TestOnlyTheSidecarsOfDeadOwnersAreStale(t *testing.T) {
	alive := func(pid int) bool { return pid == 2000 }
	listing := "plug-net-abc-1000\t1000\n" + // dead owner: a killed run
		"plug-net-abc-2000\t2000\n" + // live owner: another session, right now
		"plug-net-abc-3000\t3000\n" + // this process's own PID, reused since
		"plug-net-abc-x\t\n" + // no owner label
		"\n"
	got := staleSidecars(listing, 3000, alive)
	want := []string{"plug-net-abc-1000", "plug-net-abc-3000"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stale = %q, want %q", got, want)
	}
	if got := staleSidecars("", 1, alive); len(got) != 0 {
		t.Errorf("an empty listing produced %q", got)
	}
}

// What the sidecar always carries, whatever the profile: without these the
// container cannot open a TUN at all, and the failure would surface as a tunnel
// that never comes up rather than as a missing flag.
func TestTheSidecarCarriesWhatTheDatapathNeeds(t *testing.T) {
	got := strings.Join(sidecarArgs(config{host: "h.example", port: "2200"},
		[]string{"--network=plug-e2e_edge", "--publish=3000:3000"}, []string{"-s", "api:8080:8080"}, "arm64", "plug-net-1", "softwarity/plug:x", testOwner), " ")

	for _, want := range []string{
		"--cap-add NET_ADMIN",                // the TUN device and its routes
		"--cap-add SYS_ADMIN",                // the per-launch mount namespace
		"--device /dev/net/tun:/dev/net/tun", // the device plug opens
		"--security-opt apparmor:unconfined", // the host AppArmor profile blocks the mount ns bind
		"-e PLUG_CORE=1",                     // run the core directly: no profile to read in there
		"-e PLUG_CORE_HOST=h.example",
		"-e PLUG_CORE_PORT=2200",
		"--network=plug-e2e_edge",        // where the agent is reachable from
		"--publish=3000:3000",            // what the user's line published
		"/opt/plug/bin/plug-linux-arm64", // the daemon's architecture, not this machine's
		"-s api:8080:8080",               // the stance travels to the sidecar
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the sidecar is missing %q:\n  %s", want, got)
		}
	}
}

// A profile for a cluster on this machine names it localhost, and inside the
// sidecar localhost is the sidecar: a k3d cluster tried from the machine it
// runs on was refused with "connection refused" until the sidecar was pointed
// at the docker host.
func TestALoopbackProfileIsDialledThroughTheDockerHost(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "127.0.1.1", "::1"} {
		got := strings.Join(sidecarArgs(config{host: host, port: "22222"}, nil, []string{"-c"}, "amd64", "n", "img", testOwner), " ")
		for _, want := range []string{
			"-e PLUG_CORE_HOST=host.docker.internal",
			"--add-host host.docker.internal:host-gateway",
			"-e PLUG_CORE_PORT=22222",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("profile host %s: the sidecar is missing %q:\n  %s", host, want, got)
			}
		}
	}
	got := strings.Join(sidecarArgs(config{host: "h.example", port: "2222"}, nil, []string{"-c"}, "amd64", "n", "img", testOwner), " ")
	if !strings.Contains(got, "-e PLUG_CORE_HOST=h.example") || strings.Contains(got, "--add-host") {
		t.Errorf("a remote host must reach the sidecar as the profile has it, and nothing added:\n  %s", got)
	}
}

// `plug --dockerrun docker run …` must exit as the container did, or a script
// that checks $? is told the wrong thing about work it did not watch.
func TestExitCodeMirrorsTheContainer(t *testing.T) {
	if got := exitCodeOf(nil); got != 0 {
		t.Errorf("a container that succeeded reported %d", got)
	}
	// The shape docker itself produces: a real exit status, carried through.
	cmd := exec.Command("sh", "-c", "exit 7")
	if got := exitCodeOf(cmd.Run()); got != 7 {
		t.Errorf("a container that exited 7 reported %d", got)
	}
	// Anything that is not an exit status is a failure to RUN it, which is ours
	// and not the container's: 1, and never 0, which would read as success.
	if got := exitCodeOf(errors.New("docker is not installed")); got != 1 {
		t.Errorf("a failure to start reported %d, want 1", got)
	}
}

// The projection into the user's container: the workload's env through an
// --env-file (sorted, 0600, in the session directory). dockerRunCmd then
// places it before the user's args.
//
// Through a file and not -e, because the workload's variables are its secrets
// and the argv of `docker run` is readable by every process on the machine for
// as long as the container runs. The assertion that matters is the negative
// one: no value appears on the command line.
func TestDockerProjectionFlagsAndPlacement(t *testing.T) {
	set := map[string]string{"PGPASSWORD": "s3cret", "APP_DB_HOST": "odb"}
	envFile := filepath.Join(t.TempDir(), "env")
	flags, env, err := dockerProjectionFlags(set, envFile)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--env-file", envFile}
	if !reflect.DeepEqual(flags, want) {
		t.Fatalf("flags = %v\nwant %v", flags, want)
	}
	if len(env) != 0 {
		t.Fatalf("single-line values need nothing in the docker CLI's environment, got %v", env)
	}
	body, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "APP_DB_HOST=odb\nPGPASSWORD=s3cret\n" {
		t.Fatalf("env file = %q", body)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(envFile); fi.Mode().Perm() != 0o600 {
			t.Errorf("the env file is %v, want 0600: it holds the workload's secrets", fi.Mode().Perm())
		}
	}
	full := dockerRunCmd(dockerRunLine{user: []string{"-e", "PGPASSWORD=mine", "img"}}, "side", "/r", flags)
	joined := strings.Join(full, " ")
	if strings.Contains(joined, "s3cret") {
		t.Fatalf("the workload's secret is on docker's command line: %s", joined)
	}
	// Ours are spliced right after `run` and before the user's args. docker
	// reads every --env-file first and the -e flags after them, last one wins,
	// so the user's PGPASSWORD=mine takes precedence wherever it sits; keeping
	// ours first is what makes that also true of a reader's intuition.
	if !strings.Contains(joined, "--env-file "+envFile) || !strings.Contains(joined, "-e PGPASSWORD=mine") {
		t.Fatalf("both the env file and the user's -e must be present: %s", joined)
	}
	if strings.Index(joined, "--env-file") > strings.Index(joined, "PGPASSWORD=mine") {
		t.Fatalf("ours must come before the user's: %s", joined)
	}
	// Written once: a second write at the same path is refused rather than made
	// through whatever is there now.
	if _, _, err := dockerProjectionFlags(set, envFile); err == nil {
		t.Error("the env file was overwritten in place; it must be created exclusively")
	}
}

// Every docker call of --dockerrun goes through dockerCommand, and the launcher
// that makes them is the setuid helper with its $PATH narrowed to the system
// directories. Docker Desktop's CLI is not in those, so a bare exec.Command
// found nothing; and docker is the user's tool, whose ~/.docker holds their
// context and logins. The helper must find docker where the HUMAN's $PATH
// says, and hand that $PATH on, while the argv stays the one the caller wrote.
func TestDockerIsResolvedInTheHumansPathNotTheNarrowedOne(t *testing.T) {
	// A docker that exists only in the human's PATH, and a narrowed PATH with
	// nothing in it, the way securePath leaves a privileged launcher.
	userDir := t.TempDir()
	fake := filepath.Join(userDir, "docker")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	savedPath, savedNarrowed := userPath, pathNarrowed
	userPath, pathNarrowed = userDir, true
	defer func() { userPath, pathNarrowed = savedPath, savedNarrowed }()

	cmd := dockerCommand("version", "-f", "{{.Server.Arch}}")
	if want := []string{"docker", "version", "-f", "{{.Server.Arch}}"}; !reflect.DeepEqual(cmd.Args, want) {
		t.Fatalf("argv = %q, want %q: the helper must not touch what it is asked to run", cmd.Args, want)
	}
	// lookPathIn reads the Unix execute bit, which a Windows file never carries;
	// no launcher is setuid there either, so its $PATH is never narrowed and
	// exec.Command's own lookup is the one that counts.
	if runtime.GOOS != "windows" {
		if cmd.Err != nil {
			t.Fatalf("docker was looked up in the narrowed PATH only: %v", cmd.Err)
		}
		if cmd.Path != fake {
			t.Fatalf("docker resolved to %q, want the human's %q", cmd.Path, fake)
		}
	}
	var paths []string
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "PATH=") {
			paths = append(paths, kv)
		}
	}
	if !reflect.DeepEqual(paths, []string{"PATH=" + userDir}) {
		t.Fatalf("docker's PATH = %v, want the human's alone: the credential helpers it spawns are found through it", paths)
	}

	// Nothing narrowed (Linux capabilities, Windows, an unprivileged run): the
	// command is exactly what exec.Command gives, environment inherited.
	pathNarrowed = false
	plain := dockerCommand("rm", "-f", "plug-net-x")
	if want := []string{"docker", "rm", "-f", "plug-net-x"}; !reflect.DeepEqual(plain.Args, want) {
		t.Fatalf("argv = %q, want %q", plain.Args, want)
	}
	if plain.Env != nil {
		t.Fatalf("an unnarrowed run must inherit its environment, got %v", plain.Env)
	}

	// The user's own `docker run` takes the same road: the line dockerRunCmd
	// splices is handed over whole, "docker" at its head.
	full := dockerRunCmd(dockerRunLine{user: []string{"--rm", "img"}}, "side", "/r", nil)
	if got := dockerCommand(full[1:]...).Args; !reflect.DeepEqual(got, full) {
		t.Fatalf("the user's line reached docker as %q, want %q", got, full)
	}
}

// docker's env-file holds one variable per line and takes the value verbatim,
// so a value with a newline in it cannot be a line. Those travel the one other
// way docker offers that keeps them off the argv: a bare KEY line, which makes
// the docker CLI read the variable from its own environment, and that
// environment is the second return value.
func TestDockerProjectionCarriesMultiLineValuesThroughTheCLIEnvironment(t *testing.T) {
	pem := "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	set := map[string]string{"TLS_CERT": pem, "PLAIN": "x"}
	envFile := filepath.Join(t.TempDir(), "env")
	flags, env, err := dockerProjectionFlags(set, envFile)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(flags, []string{"--env-file", envFile}) {
		t.Fatalf("flags = %v", flags)
	}
	body, _ := os.ReadFile(envFile)
	if string(body) != "PLAIN=x\nTLS_CERT\n" {
		t.Fatalf("env file = %q: the multi-line value must be a bare key, the rest unchanged", body)
	}
	if !reflect.DeepEqual(env, []string{"TLS_CERT=" + pem}) {
		t.Fatalf("docker CLI environment = %q, want the multi-line value and nothing else", env)
	}
	// And nothing at all when there is nothing to project: no empty file, no flag.
	none := filepath.Join(t.TempDir(), "env")
	if flags, env, err := dockerProjectionFlags(nil, none); err != nil || len(flags) != 0 || len(env) != 0 {
		t.Fatalf("an empty projection produced %v %v %v", flags, env, err)
	}
	if _, err := os.Stat(none); err == nil {
		t.Error("an empty projection still wrote an env file")
	}
}

// A path of a workload's share reaches the container as a sub-path of the one
// cifs volume, at its cluster path: read-only for a file mount, never filled
// from the image, and a comma in a path stays in the path.
func TestDockerSubpathMount(t *testing.T) {
	for _, tc := range []struct {
		p    string
		ro   bool
		want string
	}{
		{"/etc/tls", true, "type=volume,src=v,dst=/etc/tls,volume-subpath=etc/tls,volume-nocopy,readonly"},
		{"/run/secrets/db_pass", true, "type=volume,src=v,dst=/run/secrets/db_pass,volume-subpath=run/secrets/db_pass,volume-nocopy,readonly"},
		{"/data/", false, "type=volume,src=v,dst=/data/,volume-subpath=data,volume-nocopy"},
		{"/a,b", false, `type=volume,src=v,"dst=/a,b","volume-subpath=a,b",volume-nocopy`},
	} {
		if got := dockerSubpathMount("v", tc.p, tc.ro); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.p, got, tc.want)
		}
	}
}
