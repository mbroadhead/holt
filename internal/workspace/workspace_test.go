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
