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
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	gitInit(t, filepath.Join(dir, "web"))
	os.MkdirAll(filepath.Join(dir, "env"), 0o755)
	os.WriteFile(filepath.Join(dir, "env", "compose.yml"), []byte("services: {}\n"), 0o644)
	load := func(body string) (*Workspace, error) {
		file := filepath.Join(dir, "shop.yml")
		os.WriteFile(file, []byte("name: shop\n"+body), 0o644)
		return Load(file)
	}

	ws, err := load("members:\n  web: { path: web, web_port: app }\ncompose_files: [env/compose.yml]\n")
	if err != nil {
		t.Fatal(err)
	}
	if ws.ComposeFiles[0] != filepath.Join(dir, "env", "compose.yml") || ws.Members["web"].WebPort != "app" {
		t.Fatalf("%+v", ws)
	}
	for body, want := range map[string]string{
		"members:\n  web: { path: web }\ncompose_files: [env/missing.yml]\n":               "compose_files",
		"members:\n  web: { path: web, web_port: app, compose: { build: ., port: 80 } }\n": "drop one",
		// compose reads a member's checkout unapproved, so it must not be a source's clone.
		"members:\n  web: { path: " + filepath.Join(config.SourcesDir(), "other", "x") + " }\n": "inside holt's clones",
	} {
		if _, err := load(body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", body, err, want)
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
