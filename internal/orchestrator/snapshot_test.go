package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

type snapDriver struct {
	*fakeDriver
	restores []string // instance<snapshot:services
	held     []string // snapshot data the driver has
	deleted  []string
}

func (d *snapDriver) Up(ctx context.Context, inst *registry.Instance, spec driver.Spec) error {
	if spec.Restore != nil {
		d.restores = append(d.restores, inst.Name+"<"+spec.Restore.Name+":"+strings.Join(spec.Restore.Services, ","))
	}
	return d.fakeDriver.Up(ctx, inst, spec)
}
func (d *snapDriver) Snapshot(_ context.Context, _ *registry.Instance, name string, services []string) ([]string, error) {
	d.held = append(d.held, name)
	return services, nil
}
func (d *snapDriver) DeleteSnapshot(_ context.Context, name string) error {
	d.deleted = append(d.deleted, name)
	d.held = slices.DeleteFunc(d.held, func(h string) bool { return h == name })
	return nil
}
func (d *snapDriver) Snapshots(context.Context) ([]string, error) { return d.held, nil }

func TestSnapshotRestoresNewInstances(t *testing.T) {
	main, wt := setup(t)
	d := &snapDriver{fakeDriver: &fakeDriver{ups: map[string][]string{}}}
	o := Orchestrator{Driver: d}
	ctx := context.Background()
	m, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	registry.Update(func(r *registry.Registry) error {
		r.Instances[m.Name].Done = map[string]bool{"load-dump": true}
		return nil
	})
	if _, err := o.Snapshot(ctx, "nope", "", false); err == nil {
		t.Fatal("snapshot of a workspace with no instance")
	}
	snap, err := o.Snapshot(ctx, "myapp", "", false)
	if err != nil || snap.From != m.Name || snap.Services["postgres"] != "15" || !snap.Done["load-dump"] {
		t.Fatalf("%+v %v", snap, err)
	}
	if _, err := o.Snapshot(ctx, "myapp", "", false); err == nil || !strings.Contains(err.Error(), "--refresh") {
		t.Fatalf("second snapshot without --refresh: %v", err)
	}
	if _, err := o.Snapshot(ctx, "myapp", "", true); err != nil {
		t.Fatal(err)
	}

	w, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{w.Name + "<myapp:postgres,redis"}; !slices.Equal(d.restores, want) {
		t.Fatalf("restores %v, want %v", d.restores, want)
	}
	if reg, _ := registry.Read(); !reg.Instances[w.Name].Done["load-dump"] {
		t.Fatal("once-steps the snapshot holds were not inherited")
	}
	if _, _, err := o.Up(ctx, wt); err != nil || len(d.restores) != 1 {
		t.Fatalf("restored again on a later up: %v %v", d.restores, err)
	}

	// A named snapshot restores only with --from, and only into a new instance.
	if _, err := o.Snapshot(ctx, "myapp", "Bad.Name", false); err == nil {
		t.Fatal("bad snapshot name accepted")
	}
	if _, err := o.Snapshot(ctx, "myapp", "seeded", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.UpFrom(ctx, wt, "seeded"); err == nil || !strings.Contains(err.Error(), "already has data") {
		t.Fatalf("--from on an instance with data: %v", err)
	}
	if _, err := o.Destroy(ctx, Target{Instance: w.Name}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.UpFrom(ctx, wt, "nope"); err == nil || !strings.Contains(err.Error(), "no snapshot myapp.nope") {
		t.Fatalf("--from a missing snapshot: %v", err)
	}
	if _, _, err := o.UpFrom(ctx, wt, "seeded"); err != nil {
		t.Fatal(err)
	}
	if got := d.restores[len(d.restores)-1]; got != w.Name+"<myapp.seeded:postgres,redis" {
		t.Fatalf("got %s", got)
	}

	// A different postgres version starts empty; redis still restores.
	if _, err := o.Destroy(ctx, Target{Instance: w.Name}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(wt, "holt.local.yml"), []byte("services:\n  postgres: { version: \"16\" }\n"), 0o644)
	if _, _, err := o.Up(ctx, wt); err != nil {
		t.Fatal(err)
	}
	if got := d.restores[len(d.restores)-1]; got != w.Name+"<myapp:redis" {
		t.Fatalf("got %s", got)
	}

	// Prune keeps a snapshot in use, and drops it once no instance is left,
	// along with snapshot data that has no record.
	d.held = append(d.held, "ghost")
	items, _ := o.Prune(ctx, false)
	if len(items) != 1 || items[0].Kind != "snapshot" || items[0].Name != "ghost" {
		t.Fatalf("%+v", items)
	}
	o.Destroy(ctx, Target{Instance: w.Name})
	o.Destroy(ctx, Target{Instance: m.Name})
	if _, err := o.Prune(ctx, true); err != nil {
		t.Fatal(err)
	}
	slices.Sort(d.deleted)
	if reg, _ := registry.Read(); len(reg.Snapshots) != 0 || !slices.Equal(d.deleted, []string{"ghost", "myapp", "myapp.seeded"}) {
		t.Fatalf("left %v, deleted %v", reg.Snapshots, d.deleted)
	}
}
