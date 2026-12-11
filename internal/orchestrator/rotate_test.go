package orchestrator

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/dataset"
)

// Rotation encrypts each dataset again to a new key, kept in the same store,
// and the old key opens none of the new files.
func TestRotateKey(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	me, pub, _ := dataset.Keygen()
	t.Setenv("HOLT_AGE_KEY", me)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	web := filepath.Join(base, "web")
	repo(t, web, map[string]string{"README": "web"})
	wsDir := filepath.Join(cfg, "workspaces")
	os.MkdirAll(wsDir, 0o755)

	old, _, _ := dataset.Keygen()
	plain := filepath.Join(base, "dump.sql")
	os.WriteFile(plain, []byte("INSERT 1;\n"), 0o600)
	sum, err := dataset.Encrypt(plain, filepath.Join(wsDir, "dump.sql.age"), []byte(old))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(wsDir, "shop.yml"), []byte(fmt.Sprintf(`name: shop
members:
  web: { path: %s }
secrets:
  recipients: [%s]
  backends:
    team: { type: age, file: team.age }
  values:
    DATA_KEY: { from: team }
datasets:
  db: { url: dump.sql.age, sha256: %s, key: DATA_KEY, run: cat }
  other: { url: dump.sql.age, sha256: %s, run: cat }
`, web, pub, sum, sum)), 0o644)
	plan, err := Resolve(web)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Resolver().Set("DATA_KEY", "team", []byte(old)); err != nil {
		t.Fatal(err)
	}

	out := t.TempDir()
	done, err := plan.RotateKey(context.Background(), "DATA_KEY", out)
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 1 || done[0].Dataset != "db" || done[0].URL != done[0].File ||
		filepath.Base(done[0].File) != "dump.sql."+done[0].SHA256[:12]+".age" {
		t.Fatalf("rotated %+v", done)
	}
	key, err := plan.Resolver().Value(context.Background(), "DATA_KEY")
	if err != nil || string(key) == old {
		t.Fatalf("the key was not replaced: %v", err)
	}
	r, err := dataset.Open(done[0].File, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if string(got) != "INSERT 1;\n" {
		t.Fatalf("the new file holds %q", got)
	}
	if _, err := dataset.Open(done[0].File, []byte(old)); err == nil {
		t.Fatal("the old key opens the new file")
	}
	if _, err := plan.RotateKey(context.Background(), "NOPE", out); err == nil || !strings.Contains(err.Error(), "no dataset") {
		t.Fatalf("a key no dataset uses: %v", err)
	}
}
