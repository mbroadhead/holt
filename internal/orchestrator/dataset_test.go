package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/dataset"
	"github.com/mbroadhead/holt/internal/router"
)

// An encrypted dataset loads, decrypted, once per file: a second up skips it,
// a new file (a new sha256) loads again, and so does a step after it. A
// failing done_when loads a recorded one again, and reruns its after step.
func TestDatasetLoadsOncePerFile(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	Confirm = func(string) bool { return true }
	t.Cleanup(func() { Confirm = nil })
	base, _ := filepath.EvalSymlinks(t.TempDir())
	web := filepath.Join(base, "web")
	repo(t, web, map[string]string{"README": "web"})

	wsDir := filepath.Join(cfg, "workspaces")
	os.MkdirAll(wsDir, 0o755)
	key, _, err := dataset.Keygen()
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(base, "data.key")
	os.WriteFile(keyFile, []byte(key+"\n"), 0o600)
	write := func(body string) {
		plain := filepath.Join(base, "dump.sql")
		os.WriteFile(plain, []byte(body), 0o600)
		os.Remove(filepath.Join(wsDir, "dump.sql.age")) // encrypt never overwrites
		sum, err := dataset.Encrypt(plain, filepath.Join(wsDir, "dump.sql.age"), []byte(key))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(wsDir, "shop.yml"), []byte(fmt.Sprintf(`name: shop
members:
  web: { path: %s }
secrets:
  values:
    DATA_KEY: { from: "file:%s" }
datasets:
  db:
    url: dump.sql.age
    sha256: %s
    key: DATA_KEY
    run: cat >> loaded.log
    done_when: test -s loaded.log
bootstrap:
  - name: sanitize
    after: db
    run: echo sanitized >> loaded.log
`, web, keyFile, sum)), 0o644)
	}
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}, Router: &fakeRouter{routes: map[string]router.Route{}}}
	up := func() {
		t.Helper()
		if _, _, err := o.Up(context.Background(), web); err != nil {
			t.Fatal(err)
		}
	}
	write("one\n")
	up()
	up()
	if got, _ := os.ReadFile(filepath.Join(web, "loaded.log")); string(got) != "one\nsanitized\n" {
		t.Fatalf("after two ups: %q", got)
	}
	os.Remove(filepath.Join(web, "loaded.log"))
	up()
	if got, _ := os.ReadFile(filepath.Join(web, "loaded.log")); string(got) != "one\nsanitized\n" {
		t.Fatalf("after its files went: %q", got)
	}
	write("two\n")
	up()
	if got, _ := os.ReadFile(filepath.Join(web, "loaded.log")); string(got) != "one\nsanitized\ntwo\nsanitized\n" {
		t.Fatalf("after a new file: %q", got)
	}
}

// Prune lists downloads no workspace file names, and parts of downloads that
// stopped over an hour ago, and keeps the rest.
func TestPruneDownloads(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	named, unnamed := strings.Repeat("a", 64), strings.Repeat("b", 64)
	os.MkdirAll(filepath.Join(cfg, "workspaces"), 0o755)
	os.WriteFile(filepath.Join(cfg, "workspaces", "shop.yml"), []byte(fmt.Sprintf(
		"name: shop\nmembers:\n  web: { path: /tmp }\ndatasets:\n  db: { url: gs://b/x, sha256: %s, run: cat }\n", named)), 0o644)
	dir := downloads()
	os.MkdirAll(dir, 0o700)
	for _, f := range []string{named, unnamed, named + ".1.part", named + ".2.part"} {
		os.WriteFile(filepath.Join(dir, f), nil, 0o600)
	}
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(filepath.Join(dir, named+".1.part"), old, old)

	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	items, err := o.Prune(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range items {
		got = append(got, it.Kind+":"+it.Name)
	}
	if want := []string{"dataset:" + named + ".1.part", "dataset:" + unnamed}; !slices.Equal(got, want) {
		t.Fatalf("prune found %v, want %v", got, want)
	}
	left, _ := os.ReadDir(dir)
	var names []string
	for _, f := range left {
		names = append(names, f.Name())
	}
	if want := []string{named, named + ".2.part"}; !slices.Equal(names, want) {
		t.Fatalf("left %v, want %v", names, want)
	}
}

// A remote source edited in its clone is skipped by workspace.All, and its
// workspaces may still name downloads: none is listed.
func TestPruneKeepsDownloadsOfAnEditedSource(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	named := strings.Repeat("a", 64)
	team := filepath.Join(t.TempDir(), "team")
	repo(t, team, map[string]string{"shop.yml": fmt.Sprintf(
		"name: shop\nmembers:\n  web: { path: /tmp }\ndatasets:\n  db: { url: gs://b/x, sha256: %s, run: cat }\n", named)})
	os.WriteFile(filepath.Join(cfg, "config.yml"), []byte("workspace_dirs:\n  - git: "+team+"\n"), 0o644)
	c, _ := config.Load()
	src := c.Sources()[0]
	if _, _, err := src.Pull(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(src.Dir(), "shop.yml"), []byte("edited\n"), 0o644)
	os.MkdirAll(downloads(), 0o700)
	os.WriteFile(filepath.Join(downloads(), named), nil, 0o600)
	items, err := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}.Prune(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(downloads(), named)); err != nil || len(items) != 0 {
		t.Fatalf("prune took %v: %v", items, err)
	}
}
