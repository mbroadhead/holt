package cli

import (
	"os"
	"path/filepath"
	"testing"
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
	if _, err := checkoutLock(dir, "watch", "b", 2); err == nil {
		t.Fatal("a second claim won while the first holds it")
	}
	release()
	if r, err := checkoutLock(dir, "watch", "b", 2); err != nil {
		t.Fatal(err)
	} else {
		r()
	}
	if data, _ := os.ReadFile(filepath.Join(dir, ".holt", ".gitignore")); string(data) != "*\n" {
		t.Fatalf(".holt is not ignored: %q", data)
	}
}
