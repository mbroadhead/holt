package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// checkoutLock claims a scope: checkout process for one checkout: whatever
// instance asks, one copy runs. The claim is a lock on the pid file, which
// the kernel drops when its holder exits: a stale file is no claim, and two
// claimants can never both win. The file is close-on-exec, so no child
// inherits the claim; keepOnExec hands it to the process holt run execs.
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

// keepOnExec clears close-on-exec on the lock, right before syscall.Exec,
// so the exec'd process holds the claim itself.
func keepOnExec(f *os.File) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_SETFD, 0); errno != 0 {
		return errno
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
