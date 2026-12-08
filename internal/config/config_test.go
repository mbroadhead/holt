package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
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
	} {
		if got := (Config{Worktrees: tmpl}).WorktreePath("/src/pbx/checkouts/main", "pbx", "feat-x"); got != want {
			t.Errorf("%q: %s, want %s", tmpl, got, want)
		}
	}
}
