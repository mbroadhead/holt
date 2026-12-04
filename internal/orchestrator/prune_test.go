package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbroadhead/holt/internal/registry"
)

func TestPrune(t *testing.T) {
	main, wt := setup(t)
	f := &fakeDriver{ups: map[string][]string{}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	for _, d := range []string{main, wt} {
		if _, _, err := o.Up(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	os.RemoveAll(wt) // deleted by hand, so git no longer lists it either
	f.owned = []string{"myapp", "myapp-feat-x", "lost"}
	os.MkdirAll(registry.InstanceDir("lost"), 0o755)
	os.MkdirAll(registry.InstanceDir("leftover"), 0o755)

	items, err := o.Prune(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range items {
		got = append(got, it.Kind+":"+it.Name)
	}
	want := []string{"instance:myapp-feat-x", "orphan:lost", "state:leftover"}
	if !slices.Equal(got, want) {
		t.Fatalf("dry run found %v, want %v", got, want)
	}
	if len(f.destroyed) != 0 {
		t.Fatal("dry run destroyed something")
	}

	if _, err := o.Prune(ctx, true); err != nil {
		t.Fatal(err)
	}
	slices.Sort(f.destroyed)
	if !slices.Equal(f.destroyed, []string{"lost", "myapp-feat-x"}) {
		t.Fatalf("destroyed %v", f.destroyed)
	}
	reg, _ := registry.Read()
	if reg.Instances["myapp"] == nil || reg.Instances["myapp-feat-x"] != nil {
		t.Fatalf("registry after prune: %v", reg.Instances)
	}
	for _, name := range []string{"lost", "leftover", "myapp-feat-x"} {
		if _, err := os.Stat(registry.InstanceDir(name)); !os.IsNotExist(err) {
			t.Fatalf("state dir %s survived", name)
		}
	}
	if _, err := os.Stat(filepath.Join(main, ".holt", "env")); err != nil {
		t.Fatal("prune touched the live instance")
	}

	f.owned = []string{"myapp"}
	if items, _ := o.Prune(ctx, false); len(items) != 0 {
		t.Fatalf("second prune found %v", items)
	}
}
