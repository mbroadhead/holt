package gitwt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLinkFiles(t *testing.T) {
	main, wt := t.TempDir(), t.TempDir()
	write(t, filepath.Join(main, "config/master.key"), "main-key")
	write(t, filepath.Join(main, "config/credentials/development.key"), "dev")
	write(t, filepath.Join(main, "config/credentials/test.key"), "test")
	write(t, filepath.Join(main, ".env.local"), "main-env")
	write(t, filepath.Join(wt, ".env.local"), "own-env") // the worktree's own copy stays

	patterns := []string{"config/master.key", "config/credentials/*.key", ".env.local", "missing.txt"}
	linked, err := LinkFiles(main, wt, patterns)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(linked, ","); got != "config/master.key,config/credentials/development.key,config/credentials/test.key" {
		t.Fatalf("linked %s", got)
	}
	if data, _ := os.ReadFile(filepath.Join(wt, "config/master.key")); string(data) != "main-key" {
		t.Fatalf("master.key reads %q", data)
	}
	if target, _ := os.Readlink(filepath.Join(wt, "config/master.key")); target != filepath.Join(main, "config/master.key") {
		t.Fatalf("link points at %q", target)
	}
	if data, _ := os.ReadFile(filepath.Join(wt, ".env.local")); string(data) != "own-env" {
		t.Fatal("overwrote the worktree's own file")
	}

	if again, err := LinkFiles(main, wt, patterns); err != nil || len(again) != 0 {
		t.Fatalf("second run linked %v, %v", again, err)
	}
	if got, _ := LinkFiles(main, main, patterns); len(got) != 0 {
		t.Fatal("the main checkout linked to itself")
	}
}

func TestLinkFilesRejectsPathsOutsideTheCheckout(t *testing.T) {
	for _, p := range []string{"/etc/passwd", "../secrets", "config/../../x", "[bad"} {
		if err := CheckPatterns([]string{p}); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
	if err := CheckPatterns([]string{"config/*.key", "./.env"}); err != nil {
		t.Fatal(err)
	}
}
