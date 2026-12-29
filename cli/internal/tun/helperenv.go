package tun

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// The environment plug's own helpers run in.
//
// A session lays the workload's environment over this process, so that the
// command inherits it (workloadenv.go in the CLI). The helpers plug runs for
// ITSELF (ip, resolvectl, scutil, umount) are started by this same process and
// with its privilege: ambient capabilities on Linux, root on macOS. Left to
// inherit, they ran with variables the cluster chose, and a dynamic loader
// reads several of them (LD_PRELOAD, LD_AUDIT, GCONV_PATH): a library named by
// whoever answers as the agent, loaded into a process holding CAP_SYS_ADMIN.
//
// So a variable meant for the command is set through SetCommandEnv, which
// remembers what the process had there before, and every helper is started
// with the environment as it was without them. The command sees the workload's
// variables; plug's own tools never do.
var (
	commandEnvMu sync.Mutex
	commandEnv   = map[string]*string{} // key -> the value it had before, nil when it had none
)

// SetCommandEnv sets key for the command plug is about to run, and keeps it
// out of the environment of plug's own helpers.
func SetCommandEnv(key, value string) {
	commandEnvMu.Lock()
	if _, seen := commandEnv[envKey(key)]; !seen {
		if old, had := os.LookupEnv(key); had {
			commandEnv[envKey(key)] = &old
		} else {
			commandEnv[envKey(key)] = nil
		}
	}
	commandEnvMu.Unlock()
	_ = os.Setenv(key, value)
}

// HelperCommand is exec.Command for a program plug runs for itself.
func HelperCommand(path string, args ...string) *exec.Cmd {
	cmd := exec.Command(path, args...)
	cmd.Env = helperEnviron()
	return cmd
}

// HelperCommandContext is HelperCommand with a context.
func HelperCommandContext(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = helperEnviron()
	return cmd
}

// helperEnviron is this process's environment without what was set for the
// command: nil, which exec reads as "inherit", while nothing was.
func helperEnviron() []string {
	commandEnvMu.Lock()
	defer commandEnvMu.Unlock()
	if len(commandEnv) == 0 {
		return nil
	}
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, forCommand := commandEnv[envKey(k)]; forCommand {
			continue
		}
		out = append(out, kv)
	}
	for k, old := range commandEnv {
		if old != nil {
			out = append(out, k+"="+*old)
		}
	}
	return out
}

// envKey is a variable's name as the OS compares it: Windows ignores case.
func envKey(k string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(k)
	}
	return k
}
