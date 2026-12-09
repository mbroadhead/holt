package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
)

func TestMigrate(t *testing.T) {
	main, wt := setup(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	for _, d := range []string{main, wt} {
		if _, _, err := o.Up(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	to := filepath.Join(filepath.Dir(main), "src", "myapp", "checkouts", "main")
	yes := func(string, string) bool { return true }

	if _, _, err := Migrate(wt, to, yes); err == nil || !strings.Contains(err.Error(), "holt down") {
		t.Fatalf("up instances: %v", err)
	}
	for _, d := range []string{main, wt} {
		if _, err := o.Down(ctx, Target{Dir: d}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := Migrate(main, filepath.Join(filepath.Dir(main), "renamed"), yes); err == nil || !strings.Contains(err.Error(), "project: myapp") {
		t.Fatalf("project rename: %v", err)
	}
	if _, _, err := Migrate(main, to, func(string, string) bool { return false }); err == nil {
		t.Fatal("a refused move went ahead")
	}

	got, warnings, err := Migrate(wt, to, yes)
	if err != nil || got != to || len(warnings) != 0 {
		t.Fatalf("%s %v %v", got, warnings, err)
	}
	if _, err := os.Stat(main); !os.IsNotExist(err) {
		t.Fatal("the old checkout is still there")
	}
	id, err := gitwt.Identify(wt)
	if err != nil || id.CommonDir != filepath.Join(to, ".git") {
		t.Fatalf("worktree not repaired: %+v %v", id, err)
	}
	r, _ := registry.Read()
	if r.Instances["myapp"].Root != to || r.Instances["myapp-feat-x"].Root != wt {
		t.Fatalf("registry: %s %s", r.Instances["myapp"].Root, r.Instances["myapp-feat-x"].Root)
	}

	// Moving back, a workspace file naming the checkout is reported, not rewritten.
	ws := filepath.Join(config.Dir(), "workspaces")
	os.MkdirAll(ws, 0o755)
	os.WriteFile(filepath.Join(ws, "w.yml"), []byte("name: w\nmembers:\n  app: { path: "+to+" }\n"), 0o644)
	if _, warnings, err = Migrate(to, main, yes); err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "change it to "+main) {
		t.Fatalf("%v %v", warnings, err)
	}
}
