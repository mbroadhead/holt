package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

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
