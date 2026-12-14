package envgen

import (
	"os"
	"path/filepath"
	"testing"
)

// The last instance's env going leaves .holt/run, whose files are held locks.
func TestUnwriteKeepsRun(t *testing.T) {
	t.Setenv("HOLT_SETUP", "")
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".holt", "instances"), 0o755)
	os.MkdirAll(filepath.Join(root, ".holt", "run"), 0o755)
	os.WriteFile(InstanceFile(root, "a"), []byte("X=1\n"), 0o644)
	os.WriteFile(filepath.Join(root, ".holt", "run", "watch.pid"), []byte("1 a\n"), 0o644)
	if err := Unwrite(root, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".holt", "run", "watch.pid")); err != nil {
		t.Fatal("lock file removed")
	}
	if _, err := os.Stat(filepath.Join(root, ".holt", "instances")); err == nil {
		t.Fatal("instances kept")
	}
}
