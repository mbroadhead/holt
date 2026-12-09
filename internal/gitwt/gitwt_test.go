package gitwt

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestProjectName(t *testing.T) {
	for dir, want := range map[string]string{
		"/src/My App":               "my-app",
		"/src/pbx/checkouts/main":   "pbx",
		"/src/pbx/main":             "pbx",
		"/src/pbx/worktrees/master": "pbx",
		"/src/pbx/develop":          "develop",
	} {
		if got := projectName(dir); got != want {
			t.Errorf("%s: %s, want %s", dir, got, want)
		}
	}
}

// ghq get --clean-bare: repo/.git is bare, its worktrees are repo/<branch>.
func TestCleanBare(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	src := filepath.Join(dir, "src")
	run := func(d string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", d}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run(dir, "init", "-q", "-b", "main", src)
	run(src, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x")
	repo := filepath.Join(dir, "pbx")
	run(dir, "clone", "-q", "--bare", src, filepath.Join(repo, ".git"))
	run(repo, "worktree", "add", "-q", "-b", "feat", filepath.Join(repo, "feat"))
	run(repo, "worktree", "add", "-q", filepath.Join(repo, "main"), "main")

	main, err := Identify(filepath.Join(repo, "main"))
	if err != nil {
		t.Fatal(err)
	}
	feat, err := Identify(filepath.Join(repo, "feat"))
	if err != nil {
		t.Fatal(err)
	}
	if !main.Main || !main.Bare || feat.Main || main.MainRoot() != filepath.Join(repo, "main") || feat.MainRoot() != main.MainRoot() {
		t.Fatalf("main %+v feat %+v", main, feat)
	}
	if p := main.DefaultProject(); p != "pbx" {
		t.Fatal(p)
	}
	list, err := Worktrees(repo)
	if err != nil || len(list) != 2 || !list[0].Main || list[0].Branch != "main" || list[1].Main {
		t.Fatalf("%+v %v", list, err)
	}
}
