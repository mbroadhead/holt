package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/registry"
)

func TestWorktreeNewAndRm(t *testing.T) {
	main, _ := setup(t)
	os.WriteFile(filepath.Join(main, ".env.local"), []byte("secret"), 0o600)
	os.WriteFile(filepath.Join(main, ".gitignore"), []byte(".env.local\n"), 0o644)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  redis: {}\nlink_files: [.env.local]\n"), 0o644)
	git(t, main, "add", ".gitignore", "holt.yml")
	git(t, main, "commit", "-qm", "ignore")
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()

	path, inst, err := o.WorktreeNew(ctx, main, "Topic/One", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if path != main+"-topic-one" || inst.Name != "myapp-topic-one" || inst.State != "up" {
		t.Fatalf("path %s instance %s %s", path, inst.Name, inst.State)
	}
	if _, err := os.Stat(filepath.Join(path, ".holt", "env")); err != nil {
		t.Fatal("no .holt/env in the new worktree")
	}
	if _, err := os.Readlink(filepath.Join(path, ".env.local")); err != nil {
		t.Fatal(".env.local was not linked")
	}
	if _, _, err := o.WorktreeNew(ctx, main, "Topic/One", "", ""); err == nil {
		t.Fatal("a second worktree at the same path was accepted")
	}

	// An existing branch is checked out, not recreated.
	git(t, main, "branch", "existing")
	other := filepath.Join(filepath.Dir(main), "elsewhere")
	if p, _, err := o.WorktreeNew(ctx, path, "existing", other, ""); err != nil || p != other {
		t.Fatalf("existing branch: %s %v", p, err)
	}

	if _, err := WorktreeFind(main, "main"); err == nil || !strings.Contains(err.Error(), "main checkout") {
		t.Fatalf("main: %v", err)
	}
	wt, err := WorktreeFind(main, "Topic/One")
	if err != nil {
		t.Fatal(err)
	}

	// Local changes stop rm before anything is deleted.
	os.WriteFile(filepath.Join(path, "notes.txt"), []byte("wip"), 0o644)
	if _, err := o.WorktreeRm(ctx, main, wt, false); err == nil || !strings.Contains(err.Error(), "notes.txt") {
		t.Fatalf("dirty rm: %v", err)
	}
	if _, err := Find(Target{Instance: "myapp-topic-one"}); err != nil {
		t.Fatal("dirty rm destroyed the instance")
	}
	os.Remove(filepath.Join(path, "notes.txt"))

	if _, err := o.WorktreeRm(ctx, main, wt, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("worktree directory survived")
	}
	reg, _ := registry.Read()
	if reg.Instances["myapp-topic-one"] != nil {
		t.Fatal("instance survived")
	}
	if _, err := WorktreeFind(main, "Topic/One"); err == nil {
		t.Fatal("worktree still listed")
	}
	git(t, main, "rev-parse", "--verify", "Topic/One") // the branch stays
}
