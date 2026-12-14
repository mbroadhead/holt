package gitwt

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	// A plain bare clone is named by its own folder, not the one around it.
	run(dir, "clone", "-q", "--bare", src, filepath.Join(dir, "alpha.git"))
	run(filepath.Join(dir, "alpha.git"), "worktree", "add", "-q", filepath.Join(dir, "alpha-main"), "main")
	if a, err := Identify(filepath.Join(dir, "alpha-main")); err != nil || a.DefaultProject() != "alpha" {
		t.Fatalf("bare alpha.git: %q %v", a.DefaultProject(), err)
	}
	list, err := Worktrees(repo)
	if err != nil || len(list) != 2 || !list[0].Main || list[0].Branch != "main" || list[1].Main {
		t.Fatalf("%+v %v", list, err)
	}
}

func TestExclude(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull) // a global excludes file must not decide it
	dir := t.TempDir()
	if err := Exclude(dir, "holt.local.yml"); err == nil {
		t.Fatal("outside a repo: no error")
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	exclude := filepath.Join(dir, ".git", "info", "exclude")
	os.WriteFile(exclude, []byte("*.log"), 0o644) // no trailing newline
	for range 2 {
		if err := Exclude(dir, "holt.local.yml"); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(exclude)
	if got := string(data); strings.Count(got, "\nholt.local.yml\n") != 1 || !strings.HasPrefix(got, "*.log\n#") {
		t.Fatalf("%q", got)
	}
	os.WriteFile(filepath.Join(dir, "holt.local.yml"), nil, 0o644)
	if out, _ := exec.Command("git", "-C", dir, "status", "--porcelain").Output(); strings.Contains(string(out), "holt.local.yml") {
		t.Fatal("git still sees holt.local.yml")
	}

	// A tracked one: ErrTracked, and the exclude is still there for after git rm --cached.
	tracked := t.TempDir()
	exec.Command("git", "-C", tracked, "init", "-q").Run()
	os.WriteFile(filepath.Join(tracked, "holt.local.yml"), nil, 0o644)
	exec.Command("git", "-C", tracked, "add", "holt.local.yml").Run()
	for range 2 {
		if err := Exclude(tracked, "holt.local.yml"); !errors.Is(err, ErrTracked) {
			t.Fatalf("tracked: %v", err)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(tracked, ".git", "info", "exclude")); !strings.Contains(string(data), "\nholt.local.yml\n") {
		t.Fatal("no exclude for a tracked file")
	}

	// Already ignored by .gitignore: exclude is left alone.
	other := t.TempDir()
	exec.Command("git", "-C", other, "init", "-q").Run()
	os.WriteFile(filepath.Join(other, ".gitignore"), []byte("holt.local.yml\n"), 0o644)
	if err := Exclude(other, "holt.local.yml"); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(other, ".git", "info", "exclude")); strings.Contains(string(data), "holt.local.yml") {
		t.Fatal("wrote exclude though .gitignore covers it")
	}
}

func TestCheckRef(t *testing.T) {
	for _, ok := range []string{"", "main", "v1.2", "release/2", "abc1234"} {
		if err := CheckRef(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"-x", "+refs/heads/evil:refs/heads/main", "evil:main", "a b"} {
		if CheckRef(bad) == nil {
			t.Errorf("%q passed", bad)
		}
	}
}
