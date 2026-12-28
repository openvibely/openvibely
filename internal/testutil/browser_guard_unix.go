//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// browserGuardScript runs the browser in the wrapper's process group and kills that
// group if the test process disappears, so a killed or timed-out test cannot leave a
// headless browser polling a port that a later test server may reuse. On SIGTERM the
// wrapper stays alive until the browser is reaped, so callers waiting on the wrapper
// do not return while the browser is still flushing its profile directory.
const browserGuardScript = `stopping=
trap 'stopping=1' TERM
"$@" &
child=$!
while [ -z "$stopping" ] && kill -0 "$OPENVIBELY_TEST_PARENT_PID" 2>/dev/null && kill -0 "$child" 2>/dev/null; do sleep 0.5; done
if [ -z "$stopping" ] && kill -0 "$child" 2>/dev/null; then kill -KILL -- -$$; fi
wait "$child"`

// GuardBrowserProcess rewrites an unstarted browser command so the browser and its
// children die with the current test process. Callers still stop the process group
// normally; cmd.Process then refers to the wrapper, which leads the group.
func GuardBrowserProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process != nil || cmd.Err != nil || len(cmd.Args) == 0 {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = append(env, "OPENVIBELY_TEST_PARENT_PID="+strconv.Itoa(os.Getpid()))
	guardArgs := []string{"/bin/sh", "-c", browserGuardScript, "sh", cmd.Path}
	// Without a mock keychain, macOS Chrome blocks startup on securityd, which stalls for
	// many seconds when several test browsers launch concurrently.
	if browserSupportsMockKeychain(cmd.Path) {
		guardArgs = append(guardArgs, "--use-mock-keychain")
		if runtime.GOOS == "darwin" {
			// Crashpad forks during startup. On macOS its child can deadlock in
			// xpc_atfork_child's allocator mutex while Chrome waits in waitpid,
			// before the debugging endpoint exists. Test browsers do not need
			// Chrome's external crash reporter; retain normal process failures.
			guardArgs = append(guardArgs, "--disable-crashpad-for-testing")
		}
	}
	cmd.Args = append(guardArgs, cmd.Args[1:]...)
	cmd.Path = "/bin/sh"
}

func browserSupportsMockKeychain(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	return strings.Contains(name, "chrome") || strings.Contains(name, "chromium")
}

// StopBrowserProcessGroup terminates a browser started via GuardBrowserProcess and
// returns only once no live member of its process group remains. kill(-pgid, 0)
// stops matching processes that are still exiting, and such processes can finish an
// in-flight write into the profile after a caller has started removing it.
func StopBrowserProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	waited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waited)
	}()

	StopBrowserProcessGroupWithWait(cmd, waited)
}

var slowBrowserExits atomic.Uint64

// StopBrowserProcessGroupWithWait stops the entire browser group when the caller
// already owns cmd.Wait. waited must close after that single Wait call returns.
func StopBrowserProcessGroupWithWait(cmd *exec.Cmd, waited <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	grace := browserShutdownGrace(cmd.Args)
	if !waitForProcessGroup(pgid, grace) {
		// Make escalation frequency visible in verbose CI logs without logging
		// every browser launch.
		if n := slowBrowserExits.Add(1); n == 1 || n%100 == 0 {
			fmt.Fprintf(os.Stderr, "browser shutdown exceeded %s (%d escalations in this process)\n", grace, n)
		}
		// SIGKILL cannot interrupt a thread blocked in a filesystem call, so during
		// an I/O stall an exiting browser can still create profile files. Returning
		// early would race the caller's profile cleanup.
		for {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			if waitForProcessGroup(pgid, 5*time.Second) {
				break
			}
		}
	}
	<-waited
}

// Only shorten the graceful exit window for headless Linux fixtures with
// private profiles. The caller still waits for the entire group and cmd.Wait
// before removing storage, even when the browser needs a forced exit.
func browserShutdownGrace(args []string) time.Duration {
	if runtime.GOOS == "linux" {
		var headless, profile bool
		for _, arg := range args {
			if arg == "--headless" || strings.HasPrefix(arg, "--headless=") {
				headless = true
			}
			if strings.HasPrefix(arg, "--user-data-dir=") {
				profile = true
			}
		}
		if headless && profile {
			return 250 * time.Millisecond
		}
	}
	return 2 * time.Second
}

func waitForProcessGroup(pgid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if syscall.Kill(-pgid, 0) != nil && !processGroupHasLiveMembers(pgid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func processGroupHasLiveMembers(pgid int) bool {
	out, err := exec.Command("ps", "-A", "-o", "pgid=,stat=").Output()
	if err != nil {
		return false
	}
	want := strconv.Itoa(pgid)
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == want && !strings.HasPrefix(fields[1], "Z") {
			return true
		}
	}
	return false
}
