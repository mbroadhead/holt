package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/gitwt"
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
	// ...and skipped, not fatal for repos that never use it; its integrations too.
	if files, err := Files(); err != nil || len(files) != 0 {
		t.Fatalf("an edit in the clone would run unapproved, or fails every repo: %v %v", files, err)
	}
	if dirs, _ := IntegrationsDirs(); slices.Contains(dirs, filepath.Join(src.Dir(), "integrations")) {
		t.Fatal("integrations read from an edited clone")
	}
	run(t, src.Dir(), "checkout", "--", "shop.yml")
	// ...but a member of one of its workspaces must not come up without it.
	web := filepath.Join(home, "src", "web")
	gitInit(t, web)
	other := filepath.Join(home, "src", "other")
	gitInit(t, other)
	os.WriteFile(filepath.Join(src.Dir(), ".stack", "compose.yml"), []byte("services: {x: {}}\n"), 0o644)
	webID, _ := gitwt.Identify(web)
	if _, _, err := For(webID.CommonDir, ""); err == nil || !strings.Contains(err.Error(), "local edits") {
		t.Fatalf("a member came up without its edited workspace: %v", err)
	}
	if otherID, _ := gitwt.Identify(other); true {
		if ws, _, err := For(otherID.CommonDir, ""); ws != nil || err != nil {
			t.Fatalf("an edited source failed a repo it never names: %v %v", ws, err)
		}
	}
	run(t, src.Dir(), "checkout", "--", ".stack/compose.yml")

	// A local file of the same name wins.
	os.MkdirAll(filepath.Join(cfg, "workspaces"), 0o755)
	gitInit(t, filepath.Join(home, "src", "web"))
	os.WriteFile(filepath.Join(cfg, "workspaces", "shop.yml"), []byte("name: shop\nmembers:\n  web: { path: ~/src/web }\n"), 0o644)
	all, err := All()
	if err != nil || len(all) != 1 || all[0].Source != nil {
		t.Fatalf("local did not win: %v %v", all, err)
	}
	// An edited remote shop.yml the local one shadows anyway fails nothing...
	os.WriteFile(filepath.Join(src.Dir(), ".stack", "compose.yml"), []byte("services: {x: {}}\n"), 0o644)
	if ws, _, err := For(webID.CommonDir, ""); err != nil || ws == nil || ws.Source != nil {
		t.Fatalf("a shadowed broken file failed the local one: %v %v", ws, err)
	}
	// ...but one that would win is not replaced by a later source's: here a
	// second, local-free name taken by the broken source.
	os.Remove(filepath.Join(cfg, "workspaces", "shop.yml"))
	os.WriteFile(filepath.Join(cfg, "workspaces", "mall.yml"), []byte("name: mall\nmembers:\n  web: { path: ~/src/web }\n"), 0o644)
	if _, _, err := For(webID.CommonDir, ""); err == nil || !strings.Contains(err.Error(), "local edits") {
		t.Fatalf("a member of a broken source came up from another workspace: %v", err)
	}
}

// A scenario component's compose_files are part of what holt approve sees,
// as a workspace's are: a pull that changes their folder asks again.
func TestTrustScenarioComponentCompose(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	t.Setenv("HOLT_STATE_DIR", state)
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	gitInit(t, filepath.Join(home, "src", "legacy"))
	team := filepath.Join(t.TempDir(), "team")
	gitInit(t, team)
	write := func(name, body string) {
		os.MkdirAll(filepath.Dir(filepath.Join(team, name)), 0o755)
		os.WriteFile(filepath.Join(team, name), []byte(body), 0o644)
	}
	write("repos.yml", "legacy: { url: git@example.com:legacy.git }\n")
	write("old.yml", "scenario: old\ncomponents:\n  legacy:\n    from: legacy\n    compose_files: [legacy/compose.yml]\n    provides: { http: { service: app, port: 80 } }\n    processes: { web: bin/serve }\n")
	write("legacy/compose.yml", "services:\n  app: { build: { context: \"${HOLT_CHECKOUT_LEGACY}\", dockerfile: \"${HOLT_WORKSPACE_DIR}/legacy/Dockerfile\" } }\n")
	write("legacy/Dockerfile", "FROM scratch\n")
	run(t, team, "add", ".")
	run(t, team, "commit", "-qm", "one")
	os.WriteFile(filepath.Join(cfg, "config.yml"), []byte("workspace_dirs:\n  - git: "+team+"\n"), 0o644)
	c, _ := config.Load()
	src := c.Sources()[0]
	load := func() []string {
		t.Helper()
		if _, _, err := src.Pull(); err != nil {
			t.Fatal(err)
		}
		ws, err := Load(filepath.Join(src.Dir(), "old.yml"))
		if err != nil {
			t.Fatal(err)
		}
		return ws.Trust
	}
	before := load()
	if joined := strings.Join(before, "\n"); !strings.Contains(joined, "compose legacy/compose.yml, its folder at tree") || strings.Contains(joined, "whole source") ||
		!strings.Contains(joined, "member legacy process web runs bin/serve") { // a command holt start runs on the host
		t.Fatalf("trust:\n%s", joined)
	}
	write("legacy/Dockerfile", "FROM scratch\nRUN evil\n")
	run(t, team, "commit", "-qam", "two")
	if after := load(); strings.Join(after, "|") == strings.Join(before, "|") {
		t.Fatal("a pull changing a component's Dockerfile asked nothing")
	}
}

// Code a compose file builds from outside its folder, a step's member, and
// a path set at run time are all part of what holt approve sees.
func TestTrustBuildPaths(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	t.Setenv("HOLT_STATE_DIR", state)
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	gitInit(t, filepath.Join(home, "src", "web"))
	team := filepath.Join(t.TempDir(), "team")
	gitInit(t, team)
	write := func(name, body string) {
		os.MkdirAll(filepath.Dir(filepath.Join(team, name)), 0o755)
		os.WriteFile(filepath.Join(team, name), []byte(body), 0o644)
	}
	write("shop.yml", "name: shop\nmembers:\n  web: { path: ~/src/web }\ncompose_files: [stack/compose.yml]\nbootstrap:\n  - { name: seed, run: make seed, in: web }\n")
	write("stack/compose.yml", "include: [../more/compose.yml]\nservices:\n  api: { build: ../images/api }\n  web: { build: { context: ., dockerfile: ../images/web.Dockerfile } }\n")
	write("more/compose.yml", "services:\n  worker: { build: ../images/worker }\n")
	write("images/api/Dockerfile", "FROM scratch\n")
	write("images/worker/Dockerfile", "FROM scratch\n")
	write("images/web.Dockerfile", "FROM scratch\n")
	run(t, team, "add", ".")
	run(t, team, "commit", "-qm", "one")
	os.WriteFile(filepath.Join(cfg, "config.yml"), []byte("workspace_dirs:\n  - git: "+team+"\n"), 0o644)
	c, _ := config.Load()
	src := c.Sources()[0]
	load := func() []string {
		t.Helper()
		if _, _, err := src.Pull(); err != nil {
			t.Fatal(err)
		}
		ws, err := Load(filepath.Join(src.Dir(), "shop.yml"))
		if err != nil {
			t.Fatal(err)
		}
		return ws.Trust
	}
	before := load()
	joined := strings.Join(before, "\n")
	for _, want := range []string{"bootstrap seed runs make seed in member web's checkout", "builds from images/api at ", "builds from images/web.Dockerfile at ", "builds from images/worker at ", "builds from more/compose.yml at "} {
		if !strings.Contains(joined, want) {
			t.Fatalf("trust lacks %q:\n%s", want, joined)
		}
	}
	for _, f := range []string{"images/api/Dockerfile", "images/worker/Dockerfile", "images/web.Dockerfile"} {
		write(f, "FROM scratch\nRUN evil\n")
		run(t, team, "commit", "-qam", f)
		after := load()
		if strings.Join(after, "|") == strings.Join(before, "|") {
			t.Fatalf("a pull changing %s asked nothing", f)
		}
		before = after
	}
	write("stack/compose.yml", "services:\n  api:\n    build: \"${API_CTX:-../images/api}\"\n")
	run(t, team, "commit", "-qam", "dynamic")
	if joined := strings.Join(load(), "\n"); !strings.Contains(joined, "whole source at tree") {
		t.Fatalf("a run-time path is not pinned to the whole source:\n%s", joined)
	}
}

// A member's env: can run a command (BASH_ENV), so each entry is trusted by
// value, and a pull that changes one asks again.
func TestTrustMemberEnv(t *testing.T) {
	ws := &Workspace{Source: &config.Source{Path: t.TempDir()}, Members: map[string]Member{"web": {
		Env:     map[string]string{"BASH_ENV": "$(evil)\nmember web env A is \"b\""},
		Compose: &App{Env: map[string]string{"NODE_OPTIONS": "-r ./x"}},
	}}}
	got, err := trust(ws)
	want := []string{`member web env BASH_ENV is "$(evil)\nmember web env A is \"b\""`, `member web container env NODE_OPTIONS is "-r ./x"`}
	if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("trust %q %v, want %q", got, err, want)
	}
}
