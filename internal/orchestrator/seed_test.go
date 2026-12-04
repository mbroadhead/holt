package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCloneSeedsANewWorktreeFromMainBeforeSetup(t *testing.T) {
	main, _ := setup(t)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(
		"services:\n  postgres: {}\nseed: { strategy: clone }\nhooks:\n  after_create: [\"cat cloned.txt > setup-saw.txt 2>/dev/null || true\"]\n"), 0o644)
	git(t, main, "add", "holt.yml")
	git(t, main, "commit", "-qm", "clone")
	f := &fakeDriver{ups: map[string][]string{}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()

	if _, err := upNew(o, ctx, main, "early"); err == nil || !strings.Contains(err.Error(), "run holt up in") {
		t.Fatalf("clone with no main instance: %v", err)
	}
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	if len(f.clones) != 0 {
		t.Fatalf("main cloned from %v", f.clones)
	}
	if _, err := o.Down(ctx, Target{Dir: main}); err != nil {
		t.Fatal(err)
	}
	wt, err := upNew(o, ctx, main, "two")
	if err == nil || !strings.Contains(err.Error(), "needs myapp up") {
		t.Fatalf("clone with main down: %v", err)
	}
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.Up(ctx, wt); err != nil { // the retry finishes the setup
		t.Fatal(err)
	}
	if _, _, err := o.Up(ctx, wt); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.clones, []string{"myapp>myapp-two"}) {
		t.Fatalf("clones %v", f.clones)
	}
	if saw, _ := os.ReadFile(filepath.Join(wt, "setup-saw.txt")); string(saw) != "myapp" {
		t.Fatalf("after_create ran before the clone: %q", saw)
	}
}

// upNew adds a worktree for branch beside main and runs up in it.
func upNew(o Orchestrator, ctx context.Context, main, branch string) (string, error) {
	path, _, err := o.WorktreeNew(ctx, main, branch, "", "")
	return path, err
}

func TestSeedStrategyIsChecked(t *testing.T) {
	main, _ := setup(t)
	for yml, want := range map[string]string{
		"services:\n  postgres: {}\nseed: { strategy: copy }\n": "use prepare or clone",
		"services:\n  redis: {}\nseed: { strategy: clone }\n":   "no postgres service",
	} {
		os.WriteFile(filepath.Join(main, "holt.local.yml"), []byte(yml), 0o644)
		os.WriteFile(filepath.Join(main, "holt.yml"), []byte(""), 0o644)
		if _, err := Resolve(main); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v", yml, err)
		}
	}
}
