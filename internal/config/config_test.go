package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDurationAndIdle(t *testing.T) {
	for in, want := range map[string]time.Duration{"14d": 14 * 24 * time.Hour, "90m": 90 * time.Minute, "12h": 12 * time.Hour} {
		if got, err := Duration(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"x", "-1d", "1w", "-5m"} {
		if _, err := Duration(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	dir := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", dir)
	if c, err := Load(); err != nil {
		t.Fatal(err)
	} else if d, _ := c.Idle(); d != 12*time.Hour {
		t.Fatal(d)
	}
	os.WriteFile(filepath.Join(dir, "config.yml"), []byte("gc:\n  idle: 2d\n"), 0o644)
	if c, err := Load(); err != nil {
		t.Fatal(err)
	} else if d, _ := c.Idle(); d != 48*time.Hour {
		t.Fatal(d)
	}
	os.WriteFile(filepath.Join(dir, "config.yml"), []byte("gc:\n  idel: 2d\n"), 0o644)
	if _, err := Load(); err == nil {
		t.Fatal("typo accepted")
	}
}

func TestWorktreePath(t *testing.T) {
	home, _ := os.UserHomeDir()
	for tmpl, want := range map[string]string{
		"":                     "/src/pbx/checkouts/pbx-feat-x",
		"../{main}/{branch}":   "/src/pbx/checkouts/pbx/feat-x",
		"../{branch}":          "/src/pbx/checkouts/feat-x",
		"~/wt/{main}/{branch}": filepath.Join(home, "wt/pbx/feat-x"),
		"/wt/{main}/{branch}":  "/wt/pbx/feat-x",
		"~/worktrees/{host}/{owner}/{repo}/{branch}": filepath.Join(home, "worktrees/gitlab.com/group/sub/pbx/feat-x"),
	} {
		if got, err := (Config{Worktrees: tmpl}).WorktreePath("/src/pbx/checkouts/main", "pbx", "feat-x", "git@gitlab.com:group/sub/pbx.git"); err != nil || got != want {
			t.Errorf("%q: %s %v, want %s", tmpl, got, err, want)
		}
	}
	// Without the placeholders, no origin is needed; with them, a readable one is.
	if _, err := (Config{}).WorktreePath("/src/pbx", "pbx", "feat-x", ""); err != nil {
		t.Error(err)
	}
	for _, origin := range []string{"", "/local/pbx"} {
		if _, err := (Config{Worktrees: "~/wt/{owner}/{repo}/{branch}"}).WorktreePath("/src/pbx", "pbx", "feat-x", origin); err == nil {
			t.Errorf("origin %q accepted", origin)
		}
	}
}

func TestClonePath(t *testing.T) {
	home, _ := os.UserHomeDir()
	for tmpl, want := range map[string]string{
		"~/src/{host}/{owner}/{repo}": filepath.Join(home, "src/github.com/acme/pbx"),
		"/src/{repo}/checkouts/main":  "/src/pbx/checkouts/main",
	} {
		if got, err := (Config{Clones: tmpl}).ClonePath("github.com", "acme", "pbx"); err != nil || got != want {
			t.Errorf("%q: %s %v, want %s", tmpl, got, err, want)
		}
	}
	for _, tmpl := range []string{"", "src/{repo}"} {
		if _, err := (Config{Clones: tmpl}).ClonePath("github.com", "acme", "pbx"); err == nil {
			t.Errorf("%q accepted", tmpl)
		}
	}
}

func TestSourceRefusesOptionLikeValues(t *testing.T) {
	for _, in := range []string{"{ git: --upload-pack=touch /tmp/x }", "{ git: https://x/y.git, ref: --upload-pack=touch /tmp/x }"} {
		var s Source
		if err := yaml.Unmarshal([]byte(in), &s); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
	var s Source
	if err := yaml.Unmarshal([]byte("{ git: https://x/y.git, ref: v1-rc }"), &s); err != nil || s.Ref != "v1-rc" {
		t.Fatal(s, err)
	}
}
