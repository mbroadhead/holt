package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// checkoutLock claims a scope: checkout process for one checkout: whatever
// instance asks, one copy runs. The claim is a lock on the pid file, which
// the kernel drops when its holder exits: a stale file is no claim, and two
// claimants can never both win. The file is close-on-exec, so no child
// inherits the claim: holt itself holds it while the process runs (runHolding).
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
	f.Truncate(0)
	fmt.Fprintf(f, "%d %s\n", pid, instance)
	// The file stays: removing it would let a second claimant lock a new one
	// while a third still holds the old.
	return f, nil
}

// runHolding runs the process holt run would exec, as holt's child, while
// holt holds the claim: the lock is close-on-exec, so nothing the process
// starts (a daemon that outlives it, say) keeps it. Signals reach the child;
// holt exits with its status once it is gone.
func runHolding(lock *os.File, path string, args, env []string) error {
	defer lock.Close()
	cmd := exec.Command(path, args[1:]...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	sigs := make(chan os.Signal, 1)
	// Ctrl-C reaches the child from the terminal itself; holt only waits.
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		for sig := range sigs {
			cmd.Process.Signal(sig)
		}
	}()
	err := cmd.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		lock.Close()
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
