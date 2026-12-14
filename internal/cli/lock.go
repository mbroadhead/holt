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
	"time"

	"github.com/mbroadhead/holt/internal/registry"
	"golang.org/x/sys/unix"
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
	// holt died before the process it ran: that one still has the claim, if
	// it is the same process, not one that got its pid later (after a reboot).
	data, _ := os.ReadFile(file)
	st, _ := f.Stat()
	if fields := strings.Fields(string(data)); len(fields) > 2 && st != nil {
		if child, err := strconv.Atoi(fields[2]); err == nil && child > 0 && registry.Alive(child) && startedBy(child, st.ModTime()) {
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

// startedBy reports whether pid started by t, give or take ps's one-second
// resolution; false when ps cannot tell.
func startedBy(pid int, t time.Time) bool {
	out, err := exec.Command("ps", "-o", "etime=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	// [[dd-]hh:]mm:ss
	etime := strings.TrimSpace(string(out))
	var secs int
	if d, rest, ok := strings.Cut(etime, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return false
		}
		secs, etime = n*86400, rest
	}
	var hms int
	for _, p := range strings.Split(etime, ":") {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		hms = hms*60 + n
	}
	return !time.Now().Add(-time.Duration(secs+hms) * time.Second).After(t.Add(2 * time.Second))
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

// runHolding runs the process holt start would exec, as holt's child, while
// holt holds the claim: the lock is close-on-exec, so nothing the process
// starts (a daemon that outlives it, say) keeps it. Signals are passed on,
// but for those the terminal sent the child already; holt exits with the
// child's status once it is gone.
func runHolding(lock *os.File, path string, args, env []string) error {
	defer release(lock)
	cmd := exec.Command(path, args[1:]...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	// Caught, not ignored, so the child does not inherit them ignored.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		return err
	}
	recordChild(lock, cmd.Process.Pid)
	go func() {
		for sig := range sigs {
			if sig == syscall.SIGTERM || !terminalSent(cmd.Process.Pid) {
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

// terminalSent reports whether a Ctrl-C, hangup or quit holt got reached
// the child too: the terminal sends them to its foreground process group,
// and that is holt's and the child's. A child that moved to its own group,
// or holt start with no terminal or in the background, gets it from holt.
// shortcut: a kill -INT aimed at a foreground holt's pid alone is not passed
// on; tell it from the terminal's by the sender (SA_SIGINFO) if that matters.
func terminalSent(child int) bool {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	defer tty.Close()
	fg, err := unix.IoctlGetInt(int(tty.Fd()), unix.TIOCGPGRP)
	if err != nil || fg != syscall.Getpgrp() {
		return false
	}
	pg, err := syscall.Getpgid(child)
	return err == nil && pg == fg
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
