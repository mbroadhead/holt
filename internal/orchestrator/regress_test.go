package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/registry"
)

func TestSharedDBPrefixNotStolenByBranch(t *testing.T) {
	main, _ := setup(t)
	git(t, main, "worktree", "add", "-q", "-b", "development", main+"-dev")
	wt := main + "-dev"
	d := &sqlDriver{snapDriver: &snapDriver{fakeDriver: &fakeDriver{ups: map[string][]string{}}}, dbs: map[string]map[string]bool{}}
	o := Orchestrator{Driver: d}
	ctx := context.Background()
	cfg := []byte("services:\n  postgres: { isolation: shared }\n")
	for _, dir := range []string{main, wt} {
		os.WriteFile(filepath.Join(dir, "holt.yml"), cfg, 0o644)
	}
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	const srv = "myapp--postgres-16"
	d.dbs[srv] = map[string]bool{"myapp_development": false, "myapp_test": false}
	if _, _, err := o.Up(ctx, wt); err == nil || !strings.Contains(err.Error(), "myapp_development") {
		t.Fatalf("a branch instance took over main's database: %v", err)
	}
	if _, err := o.Destroy(ctx, Target{Dir: wt}); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.dbs[srv]["myapp_development"]; !ok {
		t.Error("main's myapp_development dropped by destroying the branch instance")
	}
}

func TestWtRmKeepsAnInstanceBoundThere(t *testing.T) {
	web, _ := shop(t)
	o, ctx := newOrch(), context.Background()
	if _, _, err := o.Up(ctx, web); err != nil {
		t.Fatal(err)
	}
	other := worktree(t, web, "other")
	if _, err := o.Bind(ctx, Target{Dir: web}, "web", other); err != nil {
		t.Fatal(err)
	}
	wt, err := WorktreeFind(web, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.WorktreeRm(ctx, web, wt, true); err != nil {
		t.Fatal(err)
	}

	reg, _ := registry.Read()
	if reg.Instances["shop"] == nil {
		t.Errorf("main workspace instance shop destroyed by holt wt rm of a worktree it was bound to")
	}
}

// A shared server the config adds after the first up is checked too.
func TestSharedDBPrefixCheckedWhenServerAddedLater(t *testing.T) {
	main, _ := setup(t)
	git(t, main, "worktree", "add", "-q", "-b", "development", main+"-dev")
	wt := main + "-dev"
	d := &sqlDriver{snapDriver: &snapDriver{fakeDriver: &fakeDriver{ups: map[string][]string{}}}, dbs: map[string]map[string]bool{}}
	o := Orchestrator{Driver: d}
	ctx := context.Background()
	os.WriteFile(filepath.Join(wt, "holt.yml"), []byte("services:\n  postgres: {}\n"), 0o644)
	if _, _, err := o.Up(ctx, wt); err != nil {
		t.Fatal(err)
	}
	cfg := []byte("services:\n  postgres: { isolation: shared }\n")
	for _, dir := range []string{main, wt} {
		os.WriteFile(filepath.Join(dir, "holt.yml"), cfg, 0o644)
	}
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	const srv = "myapp--postgres-16"
	d.dbs[srv] = map[string]bool{"myapp_development": false}
	if _, _, err := o.Up(ctx, wt); err == nil || !strings.Contains(err.Error(), "myapp_development") {
		t.Fatalf("a branch instance took over main's database: %v", err)
	}
	if _, err := o.Destroy(ctx, Target{Dir: wt}); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.dbs[srv]["myapp_development"]; !ok {
		t.Error("main's myapp_development dropped by destroying the branch instance")
	}
}
