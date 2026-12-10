package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	} {
		if _, err := load(body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", body, err, want)
		}
	}
}
