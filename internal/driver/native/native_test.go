package native

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/ports"
	"github.com/mbroadhead/holt/internal/registry"
)

// Runs a real redis from mise: start, status, snapshot, restore, destroy.
func TestRedisLifecycle(t *testing.T) {
	if _, err := Bin("redis", "7"); err != nil {
		t.Skip(err)
	}
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	ctx := context.Background()
	svcs, err := catalog.Resolve(map[string]string{"redis": "7"})
	if err != nil {
		t.Fatal(err)
	}
	svcs[0].Driver = "native"
	taken := map[int]bool{}
	port := func() int {
		p, err := ports.Next(taken)
		if err != nil {
			t.Fatal(err)
		}
		taken[p] = true
		return p
	}
	a := &registry.Instance{Name: "a", Services: map[string]string{"redis": "7"}, Ports: map[string]int{"redis": port()}, Drivers: map[string]string{"redis": "native"}}
	d := Driver{}
	t.Cleanup(func() { d.Destroy(ctx, a) })
	if err := d.Up(ctx, a, driver.Spec{Services: svcs}); err != nil {
		t.Fatal(err)
	}
	cli := func(inst *registry.Instance, args ...string) string {
		argv, err := d.ExecCommand(inst, "redis", append([]string{"redis-cli", "-p", strconv.Itoa(inst.Ports["redis"])}, args...), false)
		if err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	cli(a, "set", "k", "42")
	sts, _ := d.Status(ctx, a)
	if len(sts) != 1 || sts[0].State != "running" || sts[0].Health != "healthy" {
		t.Fatalf("status %+v", sts)
	}
	// Up again finds it running and starts nothing.
	if err := d.Up(ctx, a, driver.Spec{Services: svcs}); err != nil {
		t.Fatal(err)
	}
	copied, err := d.Snapshot(ctx, a, "g", []string{"redis"})
	if err != nil || len(copied) != 1 {
		t.Fatalf("snapshot %v %v", copied, err)
	}
	if got := cli(a, "get", "k"); got != "42" {
		t.Fatalf("after snapshot restart: %q", got)
	}
	b := &registry.Instance{Name: "b", Services: a.Services, Ports: map[string]int{"redis": port()}, Drivers: a.Drivers}
	t.Cleanup(func() { d.Destroy(ctx, b) })
	if err := d.Up(ctx, b, driver.Spec{Services: svcs, Restore: &driver.Restore{Name: "g", Services: []string{"redis"}}}); err != nil {
		t.Fatal(err)
	}
	if got := cli(b, "get", "k"); got != "42" {
		t.Fatalf("restored: %q", got)
	}
	if names, _ := d.Instances(ctx); strings.Join(names, ",") != "a,b" {
		t.Fatalf("instances %v", names)
	}
	if err := d.Destroy(ctx, b); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(registry.InstanceDir("b"), "data")); !os.IsNotExist(err) {
		t.Fatalf("b's data survived destroy: %v", err)
	}
	if err := d.Down(ctx, a); err != nil {
		t.Fatal(err)
	}
	if sts, _ := d.Status(ctx, a); len(sts) != 1 || sts[0].State != "exited" {
		t.Fatalf("after down: %+v", sts)
	}
	if snaps, _ := d.Snapshots(ctx); len(snaps) != 1 || snaps[0] != "g" {
		t.Fatalf("snapshots %v", snaps)
	}
}
