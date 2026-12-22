package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/dataset"
)

func gitInit(t *testing.T, dir string) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	if out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
}

func TestSharedWorkspaceFilesAndRelativePaths(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	team, _ := filepath.EvalSymlinks(t.TempDir())
	// A team repo holds the workspace file beside the members it names.
	gitInit(t, filepath.Join(team, "web"))
	gitInit(t, filepath.Join(team, "api"))
	os.MkdirAll(filepath.Join(team, "holt"), 0o755)
	os.WriteFile(filepath.Join(team, "holt", "shop.yml"), []byte(`name: shop
members:
  web: { path: ../web, env: { API: "{{ .Members.api.URL }}", BAD: "{{ .Members.nope.URL }}" } }
  api: { path: ../api, compose: { build: docker, port: 80 } }
`), 0o644)
	os.WriteFile(filepath.Join(cfg, "config.yml"), []byte("workspace_dirs: ["+filepath.Join(team, "holt")+"]\n"), 0o644)

	all, err := All()
	if err != nil || len(all) != 1 {
		t.Fatalf("all: %v %v", all, err)
	}
	if got := all[0].Members["web"].Path; got != filepath.Join(team, "web") {
		t.Fatalf("relative path resolved to %s", got)
	}
	found, err := Check()
	if err != nil {
		t.Fatal(err)
	}
	var problems []string
	for _, f := range found {
		problems = append(problems, f.Problem)
	}
	joined := strings.Join(problems, "\n")
	if len(found) != 2 || !strings.Contains(joined, `no member "nope"`) || !strings.Contains(joined, "compose build folder") {
		t.Fatalf("findings:\n%s", joined)
	}

	// A file of the same name in the config dir wins.
	os.MkdirAll(filepath.Join(cfg, "workspaces"), 0o755)
	os.WriteFile(filepath.Join(cfg, "workspaces", "shop.yml"), []byte("name: shop\nmembers:\n  web: { path: "+filepath.Join(team, "web")+" }\n"), 0o644)
	if all, err = All(); err != nil || len(all) != 1 || len(all[0].Members) != 1 {
		t.Fatalf("override: %+v %v", all, err)
	}
}

func TestComposeFilesAndMemberWebPort(t *testing.T) {
	state := t.TempDir() // not resolved: on macOS under the /var symlink, as a member path is
	t.Setenv("HOLT_STATE_DIR", filepath.Join(state, "holt"))
	clone, other := filepath.Join(config.SourcesDir(), "other", "x"), filepath.Join(state, "holt-dev", "sources", "other", "y")
	os.MkdirAll(clone, 0o755)
	os.MkdirAll(other, 0o755)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	gitInit(t, filepath.Join(dir, "web"))
	os.MkdirAll(filepath.Join(dir, "env"), 0o755)
	os.WriteFile(filepath.Join(dir, "env", "compose.yml"), []byte("services: {}\n"), 0o644)
	loadIn := func(dir, body string) (*Workspace, error) {
		file := filepath.Join(dir, "shop.yml")
		os.WriteFile(file, []byte("name: shop\n"+body), 0o644)
		return Load(file)
	}
	load := func(body string) (*Workspace, error) { return loadIn(dir, body) }
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	os.WriteFile(filepath.Join(cfg, "config.yml"), []byte("workspace_dirs:\n  - git: https://example.com/acme/team.git\n"), 0o644)
	c, _ := config.Load()
	team := c.Sources()[0].Dir()
	os.MkdirAll(team, 0o755)

	ws, err := load("members:\n  web: { path: web, web_port: app }\ncompose_files: [env/compose.yml]\n")
	if err != nil {
		t.Fatal(err)
	}
	if ws.ComposeFiles[0] != filepath.Join(dir, "env", "compose.yml") || ws.Members["web"].WebPort != "app" {
		t.Fatalf("%+v", ws)
	}
	cases := map[string]string{
		"members:\n  web: { path: web }\ncompose_files: [env/missing.yml]\n":               "compose_files",
		"members:\n  web: { path: web, web_port: app, compose: { build: ., port: 80 } }\n": "drop one",
	}
	for body, want := range cases {
		if _, err := load(body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", body, err, want)
		}
	}
	// A source's compose files read a member's checkout unapproved, so it must
	// not be a source's clone. A local file's compose files are the person's own.
	clones := []string{clone, other /* another setup's */, "/" /* holds them */}
	// A case-insensitive file system names the clone in other case too.
	if upper := strings.ToUpper(clone); upper != clone {
		if _, err := os.Stat(upper); err == nil {
			clones = append(clones, upper)
		}
	}
	for _, p := range clones {
		body := "members:\n  web: { path: " + p + " }\n"
		if _, err := loadIn(team, body); err == nil || !strings.Contains(err.Error(), "holt's clones") {
			t.Errorf("source %q: got %v, want holt's clones", body, err)
		}
		if _, err := load(body); err != nil {
			t.Errorf("local %q: %v", body, err)
		}
	}
}

// Where a remote workspace's command runs, and which secret decrypts a
// dataset, are part of what a person approves: changing either asks again.
// Lines that set neither read as they did before either was named.
func TestTrustNamesMemberAndKey(t *testing.T) {
	ws := func(stepIn, dsIn, key string) []string {
		w := &Workspace{
			Source:    &config.Source{Path: t.TempDir()},
			Bootstrap: []Step{{Name: "seed", Run: "make seed", In: stepIn}},
			Datasets:  map[string]dataset.Dataset{"db": {URL: "gs://b/db.age", Run: "psql", Service: "postgres", In: dsIn, Key: key}},
		}
		got, err := trust(w)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	plain := ws("", "", "")
	if plain[0] != "bootstrap seed runs make seed" || plain[1] != `dataset db from gs://b/db.age runs psql in service "postgres"` {
		t.Fatalf("unset in and key changed the lines: %q", plain)
	}
	set := ws("api", "api", "DB_KEY")
	if set[0] != "bootstrap seed runs make seed in member api's checkout" ||
		set[1] != `dataset db from gs://b/db.age runs psql in service "postgres" in member api's checkout, decrypted with DB_KEY` {
		t.Fatalf("trust %q", set)
	}
	for _, other := range [][]string{ws("web", "api", "DB_KEY"), ws("api", "web", "DB_KEY"), ws("api", "api", "AWS_SECRET")} {
		if strings.Join(other, "|") == strings.Join(set, "|") {
			t.Fatalf("a different in or key kept the same trust: %q", other)
		}
	}
}

// A dataset's file is what its approved command is fed: a new sha256 asks again.
func TestTrustNamesDatasetSum(t *testing.T) {
	line := func(sum string) string {
		got, err := trust(&Workspace{
			Source:   &config.Source{Path: t.TempDir()},
			Datasets: map[string]dataset.Dataset{"db": {URL: "gs://b/db.sql.gz", SHA256: sum, Run: "psql", Service: "postgres"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return got[0]
	}
	a, b := line(strings.Repeat("a", 64)), line(strings.Repeat("b", 64))
	if a == b || !strings.Contains(a, strings.Repeat("a", 64)) {
		t.Fatalf("sha256 not part of the trust: %q, %q", a, b)
	}
}

func TestInclude(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	gitInit(t, filepath.Join(dir, "web"))
	gitInit(t, filepath.Join(dir, "api"))
	for _, f := range []string{"a.yml", "b.yml"} {
		os.WriteFile(filepath.Join(dir, f), []byte("services: {}\n"), 0o644)
	}
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o644)
		return p
	}
	write("base.yml", `name: base
members:
  web: { path: web, env: { A: "1", B: "2" }, link_files: [key] }
compose_files: [a.yml]
bootstrap:
  - { name: install, run: make }
`)
	ws, err := Load(write("shop.yml", `name: shop
include: [base.yml]
members:
  web: { env: { B: "3" }, link_files: [key, other] }
  api: { path: api }
compose_files: [b.yml, a.yml]
bootstrap:
  - { name: seed, run: make seed }
`))
	if err != nil {
		t.Fatal(err)
	}
	web := ws.Members["web"]
	if ws.Name != "shop" || web.Env["A"] != "1" || web.Env["B"] != "3" || web.Path != filepath.Join(dir, "web") || len(ws.Members) != 2 {
		t.Fatalf("merged %+v", ws)
	}
	if strings.Join(web.LinkFiles, ",") != "key,other" {
		t.Fatalf("link_files %v", web.LinkFiles)
	}
	if len(ws.ComposeFiles) != 2 || filepath.Base(ws.ComposeFiles[0]) != "a.yml" || filepath.Base(ws.ComposeFiles[1]) != "b.yml" {
		t.Fatalf("compose_files %v: want the included file's first, a repeat dropped", ws.ComposeFiles)
	}
	if len(ws.Bootstrap) != 2 || ws.Bootstrap[0].Name != "install" || ws.Bootstrap[1].Name != "seed" {
		t.Fatalf("bootstrap %v", ws.Bootstrap)
	}

	// A value reads as it does in a file without include.
	body := "members: { web: { path: web, env: { V: 1.10, M: 0755, D: 2024-01-01, Q: \"5\" }, compose: { port: 3000 } } }\ncompose_files: [\"a.yml\"]\n"
	write("values.yml", "name: values\n"+body)
	inc, err := Load(write("inc.yml", "name: inc\ninclude: [values.yml]\ncompose_files: [a.yml]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if e := inc.Members["web"].Env; e["V"] != "1.10" || e["M"] != "0755" || e["D"] != "2024-01-01" || e["Q"] != "5" || inc.Members["web"].Compose.Port != 3000 || len(inc.ComposeFiles) != 1 {
		t.Fatalf("values changed on the way: %v, compose_files %v", e, inc.ComposeFiles)
	}

	// Nor does a command that starts blank or indented, or the word in a comment.
	steps := "members: { web: { path: web } } # do not include: secrets\nbootstrap:\n  - name: a\n    run: |\n\n      cd app\n      ./setup\n  - name: b\n    run: |2\n        indented\n      not\n"
	plain, err := Load(write("steps.yml", "name: steps\n"+steps))
	if err != nil {
		t.Fatal(err)
	}
	if inc, err = Load(write("incsteps.yml", "name: incsteps\ninclude: [steps.yml]\n")); err != nil {
		t.Fatal(err)
	}
	for i, s := range plain.Bootstrap {
		if inc.Bootstrap[i].Run != s.Run || !strings.Contains(s.Run, "\n") {
			t.Fatalf("run %q, included %q", s.Run, inc.Bootstrap[i].Run)
		}
	}

	write("empty.yml", "# nothing yet\n")
	if _, err := Load(write("incempty.yml", "name: incempty\ninclude: [empty.yml]\nmembers: { web: { path: web } }\n")); err != nil {
		t.Fatalf("an empty included file: %v", err)
	}
	write("loop.yml", "name: loop\ninclude: [back.yml]\nmembers: { web: { path: web } }\n")
	write("back.yml", "name: back\ninclude: [loop.yml]\nmembers: { web: { path: web } }\n")
	if _, err := Load(filepath.Join(dir, "loop.yml")); err == nil || !strings.Contains(err.Error(), "includes this file") {
		t.Fatalf("a cycle loaded: %v", err)
	}
	if _, err := Load(write("out.yml", "name: out\ninclude: [../x.yml]\nmembers: { web: { path: web } }\n")); err == nil {
		t.Fatal("an include outside the folder loaded")
	}
}

// An including file's routes: entry replaces the included one's, so its
// first port keeps the service's own hostname; and an entry needs a port.
func TestRoutesIncludeAndEmpty(t *testing.T) {
	dir := t.TempDir()
	gitInit(t, filepath.Join(dir, "app"))
	os.WriteFile(filepath.Join(dir, "base.yml"), []byte("routes: { api: [8080], mail: 8025 }\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "w.yml"), []byte("name: w\ninclude: [base.yml]\nmembers: { app: { path: app } }\nroutes: { api: [9090] }\n"), 0o644)
	ws, err := Load(filepath.Join(dir, "w.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ws.Routes; len(got) != 2 || len(got["api"]) != 1 || got["api"][0] != 9090 || got["mail"][0] != 8025 {
		t.Fatalf("routes %v", got)
	}
	os.WriteFile(filepath.Join(dir, "e.yml"), []byte("name: e\nmembers: { app: { path: app } }\nroutes:\n  mail:\n"), 0o644)
	if _, err := Load(filepath.Join(dir, "e.yml")); err == nil || !strings.Contains(err.Error(), "names no container port") {
		t.Fatalf("empty entry: %v", err)
	}
}

// A script starting ./ runs the file beside the workspace file, and a
// remote source's trust names its blob: a pull changing the file asks again.
// Any other command is the checkout's, even where the folder has that file.
func TestScriptBesideWorkspaceFile(t *testing.T) {
	src, _ := filepath.EvalSymlinks(t.TempDir())
	gitInit(t, src)
	os.MkdirAll(filepath.Join(src, "ach", "bin"), 0o755)
	login := filepath.Join(src, "ach", "bin", "login")
	if _, _, err := besideFile("./ach/bin/login admin", src); err == nil {
		t.Fatal("a missing file resolved")
	}
	os.WriteFile(login, []byte("#!/bin/sh\necho v1\n"), 0o755)
	os.Symlink(login, filepath.Join(src, "link"))
	for cmd, want := range map[string]string{
		"./ach/bin/login admin":        "'" + login + "' admin",
		"./ach/bin/login":              "'" + login + "'",
		"./ach/bin/login\necho done\n": "'" + login + "'\necho done", // a multi-line script
		"./ach/bin/login\targ":         "'" + login + "'\targ",
		"ach/bin/login":                "ach/bin/login", // the checkout's, though the folder has one
		"/usr/bin/true":                "/usr/bin/true",
		"echo hi":                      "echo hi",
	} {
		if got, _, err := besideFile(cmd, src); err != nil || got != want {
			t.Fatalf("besideFile(%q) = %q %v, want %q", cmd, got, err, want)
		}
	}
	for cmd, want := range map[string]string{
		"./../etc/passwd": "leaves the workspace file's folder",
		"./link":          "symlink",
		"./ach/bin":       "no regular file",
	} {
		if _, _, err := besideFile(cmd, src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("besideFile(%q): %v, want %q", cmd, err, want)
		}
	}
	os.Remove(filepath.Join(src, "link"))
	lineAt := func() string {
		exec.Command("git", "-C", src, "add", "-A").Run()
		if out, err := exec.Command("git", "-C", src, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "x").CombinedOutput(); err != nil {
			t.Fatalf("commit: %v %s", err, out)
		}
		cmd, file, _ := besideFile("./ach/bin/login", src)
		got, err := trust(&Workspace{
			Source: &config.Source{Path: src},
			Members: map[string]Member{"achsite": {
				Scripts:     map[string]string{"login": cmd, "own": "'/opt/my tool/run' x"}, // quoted, yet no file of the source
				ScriptFiles: map[string]string{"login": file},
			}},
		})
		if err != nil || len(got) != 2 {
			t.Fatalf("trust %q %v", got, err)
		}
		return got[0]
	}
	v1 := lineAt()
	if !strings.HasPrefix(v1, "member achsite script login runs ach/bin/login, its folder at tree ") {
		t.Fatalf("trust line %q", v1)
	}
	os.WriteFile(login, []byte("#!/bin/sh\necho v2\n"), 0o755)
	v2 := lineAt()
	if v2 == v1 {
		t.Fatal("a changed script file kept the same trust")
	}
	// A helper beside it, which it may source, is pinned too.
	os.WriteFile(filepath.Join(src, "ach", "bin", "lib.sh"), []byte("x=1\n"), 0o644)
	if lineAt() == v2 {
		t.Fatal("a changed helper beside the script kept the same trust")
	}
	// A new file in a committed folder loads; a new folder asks for a commit.
	trustOf := func(file string) error {
		_, err := trust(&Workspace{Source: &config.Source{Path: src}, Members: map[string]Member{"achsite": {
			Scripts: map[string]string{"s": "'" + file + "'"}, ScriptFiles: map[string]string{"s": file}}}})
		return err
	}
	fresh := filepath.Join(src, "ach", "bin", "fresh")
	os.WriteFile(fresh, []byte("#!/bin/sh\n"), 0o755)
	if err := trustOf(fresh); err != nil {
		t.Fatalf("an uncommitted file in a committed folder: %v", err)
	}
	os.MkdirAll(filepath.Join(src, "new"), 0o755)
	newer := filepath.Join(src, "new", "run")
	os.WriteFile(newer, []byte("#!/bin/sh\n"), 0o755)
	if err := trustOf(newer); err == nil || !strings.Contains(err.Error(), "commit it") {
		t.Fatalf("an uncommitted folder: %v", err)
	}
}
