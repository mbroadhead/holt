package mux

import (
	"context"
	"errors"
	"testing"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

type fake struct {
	name  string
	ups   []driver.Spec
	calls []string
}

func (f *fake) Name() string { return f.name }
func (f *fake) Up(_ context.Context, _ *registry.Instance, s driver.Spec) error {
	f.ups = append(f.ups, s)
	return nil
}
func (f *fake) Down(context.Context, *registry.Instance) error {
	f.calls = append(f.calls, "down")
	return nil
}
func (f *fake) Destroy(context.Context, *registry.Instance) error {
	f.calls = append(f.calls, "destroy")
	if f.name == "compose" {
		return errors.New("docker is not running")
	}
	return nil
}
func (f *fake) Status(context.Context, *registry.Instance) ([]driver.ServiceStatus, error) {
	return nil, nil
}
func (f *fake) Instances(context.Context) ([]string, error) {
	if f.name == "compose" {
		return nil, errors.New("docker is not running")
	}
	return []string{"a"}, nil
}

func TestUpSplitsByDriver(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	n, c := &fake{name: "native"}, &fake{name: "compose"}
	m := Mux{Compose: c, Native: n}
	inst := &registry.Instance{Name: "x", Services: map[string]string{"postgres": "16", "redis": "7"}, Drivers: map[string]string{"redis": "native"}}
	svcs := []catalog.Resolved{{Service: catalog.Service{Name: "postgres"}}, {Service: catalog.Service{Name: "redis"}, Driver: "native"}}
	r := &driver.Restore{Name: "s", Services: []string{"postgres", "redis"}}
	if err := m.Up(context.Background(), inst, driver.Spec{Services: svcs, Restore: r}); err != nil {
		t.Fatal(err)
	}
	if len(n.ups) != 1 || n.ups[0].Services[0].Name != "redis" || n.ups[0].Restore.Services[0] != "redis" {
		t.Fatalf("native got %+v", n.ups)
	}
	if len(c.ups) != 1 || len(c.ups[0].Services) != 1 || c.ups[0].Services[0].Name != "postgres" || c.ups[0].Restore.Services[0] != "postgres" {
		t.Fatalf("compose got %+v", c.ups)
	}

	// All native: compose only stops what it ran, and destroy leaves Docker alone.
	n.ups, c.ups = nil, nil
	inst.Drivers["postgres"] = "native"
	svcs[0].Driver = "native"
	if err := m.Up(context.Background(), inst, driver.Spec{Services: svcs}); err != nil {
		t.Fatal(err)
	}
	if len(c.ups) != 0 || len(c.calls) != 1 || c.calls[0] != "down" {
		t.Fatalf("compose ran %v %v", c.ups, c.calls)
	}
	if err := m.Destroy(context.Background(), inst); err != nil {
		t.Fatalf("destroy touched compose: %v", err)
	}
	if names, err := m.Instances(context.Background()); err != nil || len(names) != 1 {
		t.Fatalf("instances %v %v", names, err)
	}
	// One compose service left: destroy asks compose too.
	delete(inst.Drivers, "postgres")
	if err := m.Destroy(context.Background(), inst); err == nil {
		t.Fatal("compose's destroy error was dropped")
	}
}
