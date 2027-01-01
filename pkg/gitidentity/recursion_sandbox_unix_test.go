//go:build darwin || linux

package gitidentity

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const forkProbe = "probe-fork-limit"

// Linux counts threads against RLIMIT_NPROC. Apply the limit in a single-threaded
// child so the Go runtime cannot race exec by starting another OS thread.
// Probe fork directly because some shells retry until the deadline expires.
const recursionSandbox = `
import errno, os, resource, sys

resource.setrlimit(resource.RLIMIT_NPROC, (1, 1))
target = sys.argv[1]
if target != "` + forkProbe + `":
    os.execv(target, [target, "--version"])

try:
    pid = os.fork()
except OSError as err:
    if err.errno == errno.EAGAIN:
        sys.exit(0)
    raise
if pid == 0:
    os._exit(0)
os.waitpid(pid, 0)
sys.exit("expected fork refusal")
`

func runIsolatedRecursionCommand(cmd *exec.Cmd) ([]byte, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	killGroup := func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Cancel = killGroup
	// Bound pipe draining too: a descendant must not keep CombinedOutput blocked.
	cmd.WaitDelay = time.Second
	defer killGroup()
	return cmd.CombinedOutput()
}

func runLimitedWrapper(t *testing.T, target, real string) ([]byte, error) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("RLIMIT_NPROC does not constrain root")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-I", "-S", "-c", recursionSandbox, target)
	cmd.Env = []string{
		"OV_GIT_REAL_EXECUTABLE=" + real,
		"PATH=" + os.Getenv("PATH"),
	}
	return runIsolatedRecursionCommand(cmd)
}

func TestWrapperRejectsItselfBeforeIdentityLookup(t *testing.T) {
	alias := filepath.Join(t.TempDir(), "git-alias")
	if err := os.Symlink(testRuntime.path, alias); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{testRuntime.path, alias} {
		out, err := runLimitedWrapper(t, testRuntime.path, target)
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 125 || !strings.Contains(string(out), "cannot use itself") {
			t.Fatalf("self target %s: %v: %s", target, err, out)
		}
	}
}

func TestRecursionSandboxPreventsChildProcesses(t *testing.T) {
	if out, err := runLimitedWrapper(t, forkProbe, "unused"); err != nil {
		t.Fatalf("sandbox fork probe: %v: %s", err, out)
	}
}

func TestRecursionSandboxDeadlineKillsChildren(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// One known child, without the process limit, to verify group cancellation.
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `sleep 30 & echo "$!"; wait`)
	out, err := runIsolatedRecursionCommand(cmd)
	if ctx.Err() != context.DeadlineExceeded || err == nil {
		t.Fatalf("expected deadline: %v", err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("child did not report its PID: %q", out)
	}
	// A terminated child may briefly remain as a zombie until the OS reaps it.
	deadline := time.Now().Add(time.Second)
	for {
		state, _ := exec.Command("ps", "-p", strconv.Itoa(child), "-o", "stat=").Output()
		if value := strings.TrimSpace(string(state)); value == "" || strings.HasPrefix(value, "Z") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %d survived group cancellation", child)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
