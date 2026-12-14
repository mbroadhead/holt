package cli

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestCheckoutLock(t *testing.T) {
	dir := t.TempDir()
	// A stale file from a crash is no claim.
	os.MkdirAll(filepath.Join(dir, ".holt", "run"), 0o755)
	os.WriteFile(filepath.Join(dir, ".holt", "run", "watch.pid"), []byte("999999 old\n"), 0o644)
	release, err := checkoutLock(dir, "watch", "a", 1)
	if err != nil {
		t.Fatal(err)
	}
	// Children holt starts must not inherit the claim.
	if flags, _, _ := syscall.Syscall(syscall.SYS_FCNTL, release.Fd(), syscall.F_GETFD, 0); flags&syscall.FD_CLOEXEC == 0 {
		t.Fatal("lock is inherited by child processes")
	}
	if _, err := checkoutLock(dir, "watch", "b", 2); err == nil {
		t.Fatal("a second claim won while the first holds it")
	}
	release.Close()
	if r, err := checkoutLock(dir, "watch", "b", 2); err != nil {
		t.Fatal(err)
	} else {
		r.Close()
	}
	if data, _ := os.ReadFile(filepath.Join(dir, ".holt", ".gitignore")); string(data) != "*\n" {
		t.Fatalf(".holt is not ignored: %q", data)
	}
}

// What the process leaves running in the background does not keep the claim.
func TestRunHoldingReleasesOnExit(t *testing.T) {
	dir := t.TempDir()
	lock, err := checkoutLock(dir, "watch", "a", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := runHolding(lock, "/bin/sh", []string{"sh", "-c", "sleep 3 >/dev/null 2>&1 &"}, os.Environ()); err != nil {
		t.Fatal(err)
	}
	if again, err := checkoutLock(dir, "watch", "b", 2); err != nil {
		t.Fatalf("a background child kept the claim: %v", err)
	} else {
		again.Close()
	}
}

// holt killed while its process runs: the process still has the claim.
func TestCheckoutLockHeldByOrphan(t *testing.T) {
	dir := t.TempDir()
	lock, err := checkoutLock(dir, "web", "a", 999999)
	if err != nil {
		t.Fatal(err)
	}
	recordChild(lock, os.Getpid()) // alive, as an orphaned child would be
	lock.Close()                   // holt is gone; the kernel drops its flock
	if again, err := checkoutLock(dir, "web", "b", 2); err == nil {
		again.Close()
		t.Fatal("a second copy started while the first process still runs")
	}
}

// A pid in the claim that a process got after the claim was written (after a
// reboot, say) is no claim.
func TestCheckoutLockReusedPid(t *testing.T) {
	dir := t.TempDir()
	lock, err := checkoutLock(dir, "web", "a", 999999)
	if err != nil {
		t.Fatal(err)
	}
	recordChild(lock, os.Getpid()) // alive, but started after the claim's time below
	lock.Close()
	old := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(dir, ".holt", "run", "web.pid"), old, old)
	again, err := checkoutLock(dir, "web", "b", 2)
	if err != nil {
		t.Fatalf("a reused pid kept the claim: %v", err)
	}
	again.Close()
}

// A signal sent to holt alone, not by the terminal, reaches the child.
func TestRunHoldingForwardsSignals(t *testing.T) {
	if terminalSent(os.Getpid()) {
		t.Skip("in a terminal's foreground group, which sends Ctrl-C to the child itself")
	}
	dir := t.TempDir()
	lock, err := checkoutLock(dir, "web", "a", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	got := filepath.Join(dir, "got")
	script := `trap 'echo int >> ` + got + `' INT; trap 'echo term >> ` + got + `; exit 0' TERM; echo up >> ` + got + `; while :; do sleep 0.05; done`
	done := make(chan error)
	go func() { done <- runHolding(lock, "/bin/sh", []string{"sh", "-c", script}, os.Environ()) }()
	for i := 0; i < 100; i++ {
		if data, _ := os.ReadFile(got); len(data) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(os.Getpid(), syscall.SIGINT) // to holt alone, as kill -INT would
	time.Sleep(200 * time.Millisecond)
	syscall.Kill(os.Getpid(), syscall.SIGTERM)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(got); string(data) != "up\nint\nterm\n" {
		t.Fatalf("the child got %q", data)
	}
	if again, err := checkoutLock(dir, "web", "b", 2); err != nil {
		t.Fatalf("the claim outlived its process: %v", err)
	} else {
		again.Close()
	}
}
