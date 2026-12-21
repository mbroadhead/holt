package native

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

// Prune stops the services the instance no longer has, and starts nothing.
func TestPruneStopsWhatIsGone(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	inst := &registry.Instance{Name: "shop"}
	os.MkdirAll(runDir("shop"), 0o755)
	for _, svc := range []string{"postgres", "redis"} {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		t.Cleanup(func() { cmd.Process.Kill() })
		os.WriteFile(filepath.Join(runDir("shop"), svc+".pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	}
	if err := (Driver{}).Up(context.Background(), inst, driver.Spec{Prune: true, Services: []catalog.Resolved{{Service: catalog.Service{Name: "redis"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, alive := pidOf(pidFile("shop", "redis")); !alive || len(running("shop")) != 1 {
		t.Fatalf("still running: %v", running("shop"))
	}
}
