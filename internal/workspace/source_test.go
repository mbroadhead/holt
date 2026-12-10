package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
)

func run(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// A team repo of workspace files, read from a git URL: pulled on request,
// members by repos.yml, a local file winning a name clash, and its commands
// and compose folders part of what holt approve sees.
func TestRemoteSource(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	t.Setenv("HOLT_STATE_DIR", state)
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	team := filepath.Join(t.TempDir(), "team")
	gitInit(t, team)
	write := func(name, body string) {
		os.MkdirAll(filepath.Dir(filepath.Join(team, name)), 0o755)
		os.WriteFile(filepath.Join(team, name), []byte(body), 0o644)
	}
	write("repos.yml", "web: { url: git@example.com:acme/web.git, path: ~/src/web }\napi: { url: git@example.com:acme/api.git }\n")
	write("shop.yml", "name: shop\nmembers:\n  web: { repo: web }\n  api: { repo: api }\ncompose_files: [.stack/compose.yml]\nbootstrap:\n  - { name: seed, run: make seed }\n")
	write(".stack/compose.yml", "services: {}\n")
	write("bad.yml", "name: bad\nmembers:\n  web: { path: ../web }\n")
	run(t, team, "add", ".")
	run(t, team, "commit", "-qm", "one")
	os.WriteFile(filepath.Join(cfg, "config.yml"), []byte("workspace_dirs:\n  - git: "+team+"\nrepos:\n  api: { path: ~/code/api }\n"), 0o644)

	c, _ := config.Load()
	src := c.Sources()[0]
	if files, err := Files(); err != nil || len(files) != 0 {
		t.Fatalf("an unfetched source is skipped, not fatal: %v %v", files, err)
	}
	if _, _, err := src.Fetched(); !errors.Is(err, config.ErrNotFetched) {
		t.Fatalf("unfetched: %v", err)
	}
	// A first pull that cloned and then failed leaves a clone with nothing
	// checked out, which the next pull must not take for local edits.
	os.MkdirAll(filepath.Dir(src.Dir()), 0o755)
	run(t, filepath.Dir(src.Dir()), "clone", "-q", "--no-checkout", team, src.Dir())
	if _, _, err := src.Pull(); err != nil {
		t.Fatal(err)
	}
	if other := (config.Source{Git: team, Ref: "v2"}); other.Dir() == src.Dir() {
		t.Fatal("two refs of one URL share a clone")
	}
	if _, err := Load(filepath.Join(src.Dir(), "bad.yml")); err == nil || !strings.Contains(err.Error(), "inside holt's clone") {
		t.Fatalf("relative member path in a remote source: %v", err)
	}
	os.Remove(filepath.Join(team, "bad.yml"))
	run(t, team, "commit", "-qam", "drop bad")
	if _, _, err := src.Pull(); err != nil {
		t.Fatal(err)
	}
	ws, err := Load(filepath.Join(src.Dir(), "shop.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if ws.Members["web"].Path != filepath.Join(home, "src", "web") || ws.Members["api"].Path != filepath.Join(home, "code", "api") {
		t.Fatalf("member paths %+v", ws.Members)
	}
	if len(ws.Trust) != 2 || ws.Trust[0] != "bootstrap seed runs make seed" || !strings.HasPrefix(ws.Trust[1], "compose .stack/compose.yml, its folder at tree ") {
		t.Fatalf("trust %q", ws.Trust)
	}
	found, _ := Check()
	if len(found) == 0 || !strings.Contains(found[0].Problem, "git clone git@example.com:acme/api.git "+filepath.Join(home, "code", "api")) {
		t.Fatalf("missing checkout: %+v", found)
	}

	// A change beside the compose file changes its trust line; one elsewhere does not.
	before := ws.Trust
	write("README.md", "hi\n")
	run(t, team, "add", ".")
	run(t, team, "commit", "-qm", "docs")
	from, to, err := src.Pull()
	if err != nil || from == to {
		t.Fatalf("pull %s %s %v", from, to, err)
	}
	if ws, _ = Load(filepath.Join(src.Dir(), "shop.yml")); strings.Join(ws.Trust, "|") != strings.Join(before, "|") || ws.Commit != to {
		t.Fatalf("unrelated change moved trust: %q", ws.Trust)
	}
	write(".stack/Dockerfile", "FROM scratch\n")
	run(t, team, "add", ".")
	run(t, team, "commit", "-qm", "image")
	src.Pull()
	if ws, _ = Load(filepath.Join(src.Dir(), "shop.yml")); ws.Trust[1] == before[1] {
		t.Fatal("a new Dockerfile beside the compose file asked nothing")
	}

	// Local edits in the clone are refused, never merged.
	os.WriteFile(filepath.Join(src.Dir(), "shop.yml"), []byte("edited\n"), 0o644)
	if _, _, err := src.Pull(); err == nil || !strings.Contains(err.Error(), "local edits") {
		t.Fatalf("dirty clone pulled: %v", err)
	}
	if _, err := Files(); err == nil || !strings.Contains(err.Error(), "local edits") {
		t.Fatalf("an edit in the clone would run unapproved: %v", err)
	}
	run(t, src.Dir(), "checkout", "--", "shop.yml")

	// A local file of the same name wins.
	os.MkdirAll(filepath.Join(cfg, "workspaces"), 0o755)
	gitInit(t, filepath.Join(home, "src", "web"))
	os.WriteFile(filepath.Join(cfg, "workspaces", "shop.yml"), []byte("name: shop\nmembers:\n  web: { path: ~/src/web }\n"), 0o644)
	all, err := All()
	if err != nil || len(all) != 1 || all[0].Source != nil {
		t.Fatalf("local did not win: %v %v", all, err)
	}
}
