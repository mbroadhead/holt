package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/mbroadhead/holt/internal/registry"
)

// checkoutLock claims a scope: checkout process for one checkout: whatever
// instance asks, one copy runs. The claim is a lock on the pid file, which
// the kernel drops when its holder exits: a stale file is no claim, and two
// claimants can never both win. The file is close-on-exec, so no child
// inherits the claim: holt itself holds it while the process runs (runHolding).
// The file also names the process (recordChild), which still claims the
// checkout while it runs, should holt die first.
func checkoutLock(checkout, process, instance string, pid int) (*os.File, error) {
	dir := filepath.Join(checkout, ".holt", "run")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// Ignored whatever the setup: a named one's env lives in .holt-<setup>.
	if ignore := filepath.Join(checkout, ".holt", ".gitignore"); !exists(ignore) {
		os.WriteFile(ignore, []byte("*\n"), 0o644)
	}
	file := filepath.Join(dir, process+".pid")
	f, err := os.OpenFile(file, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
		data, _ := os.ReadFile(file)
		fields := strings.Fields(string(data))
		holder := "another process"
		if len(fields) > 0 {
			holder = "pid " + fields[0]
		}
		if len(fields) > 1 {
			holder += " for " + fields[1]
		}
		return nil, fmt.Errorf("%s runs once per checkout, and %s runs it in %s", process, holder, checkout)
	}
	// holt died before the process it ran: that one still has the claim.
	data, _ := os.ReadFile(file)
	if fields := strings.Fields(string(data)); len(fields) > 2 {
		if child, err := strconv.Atoi(fields[2]); err == nil && child > 0 && registry.Alive(child) {
			f.Close()
			return nil, fmt.Errorf("%s runs once per checkout, and pid %d runs it in %s (if that pid is not %s, remove %s)", process, child, checkout, process, file)
		}
	}
	f.Truncate(0)
	fmt.Fprintf(f, "%d %s\n", pid, instance)
	// The file stays: removing it would let a second claimant lock a new one
	// while a third still holds the old.
	return f, nil
}

// recordChild adds the pid of the process holt runs to the claim's file.
func recordChild(lock *os.File, pid int) {
	data, _ := os.ReadFile(lock.Name())
	if fields := strings.Fields(string(data)); len(fields) >= 2 {
		lock.Truncate(0)
		lock.WriteAt(fmt.Appendf(nil, "%s %s %d\n", fields[0], fields[1], pid), 0)
	}
}

// release ends a claim whose process is gone: its pid is no claim then.
func release(lock *os.File) {
	lock.Truncate(0)
	lock.Close()
}

// runHolding runs the process holt run would exec, as holt's child, while
// holt holds the claim: the lock is close-on-exec, so nothing the process
// starts (a daemon that outlives it, say) keeps it. SIGTERM is passed on;
// holt exits with the child's status once it is gone.
func runHolding(lock *os.File, path string, args, env []string) error {
	defer release(lock)
	cmd := exec.Command(path, args[1:]...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	// The child is in holt's process group, so the terminal's Ctrl-C, hangup
	// and quit reach it already: holt catches them only to outlive the child.
	// Caught, not ignored, so the child does not inherit them ignored.
	quiet := make(chan os.Signal, 1)
	signal.Notify(quiet, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(quiet)
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	if err := cmd.Start(); err != nil {
		return err
	}
	recordChild(lock, cmd.Process.Pid)
	go func() {
		for {
			select {
			case <-quiet:
			case sig := <-term:
				cmd.Process.Signal(sig)
			}
		}
	}()
	err := cmd.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		release(lock)
		code := ee.ExitCode()
		if code < 0 { // killed by a signal
			code = 128 + int(ee.Sys().(syscall.WaitStatus).Signal())
		}
		os.Exit(code)
	}
	return err
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
