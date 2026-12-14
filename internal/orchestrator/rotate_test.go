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
	"github.com/mbroadhead/holt/internal/secrets"
	"github.com/mbroadhead/holt/internal/workspace"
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
	// A scenario whose dataset uses the same key: rotating it here would
	// leave that file encrypted to a key the store no longer holds.
	scenario := filepath.Join(wsDir, "staging.yml")
	os.WriteFile(scenario, []byte(fmt.Sprintf("name: staging\nmembers:\n  web: { path: %s }\ndatasets:\n  db: { url: dump.sql.age, sha256: %s, key: DATA_KEY, run: cat }\n", web, sum)), 0o644)
	if _, err := plan.RotateKey(context.Background(), "DATA_KEY", out); err == nil || !strings.Contains(err.Error(), "staging.yml") {
		t.Fatalf("rotated a key another file's datasets use: %v", err)
	}
	if key, _ := plan.Resolver().Value(context.Background(), "DATA_KEY"); string(key) != old {
		t.Fatal("the refused rotation replaced the key")
	}
	os.Remove(scenario)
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
	// What to do next names the store, the workspace file, and each step.
	steps := plan.RotateNextSteps("DATA_KEY", done)
	real, _ := filepath.EvalSymlinks(wsDir) // macOS: /var is /private/var
	for _, want := range []string{filepath.Join(real, "team.age"), "no instance on this machine can load", "1. in " + filepath.Join(real, "shop.yml"), "2. commit"} {
		if !strings.Contains(steps, want) {
			t.Errorf("next steps lack %q:\n%s", want, steps)
		}
	}
	if strings.Contains(steps, "upload") {
		t.Errorf("a local dataset was given an upload step:\n%s", steps)
	}
	remote := []Rotated{{Dataset: "db", File: "/out/dump.sql.abc.age", URL: "gs://bucket/dump.sql.abc.age"}}
	if steps := plan.RotateNextSteps("DATA_KEY", remote); !strings.Contains(steps, "1. upload") ||
		!strings.Contains(steps, "gcloud storage cp -n /out/dump.sql.abc.age gs://bucket/dump.sql.abc.age") || !strings.Contains(steps, "3. commit") {
		t.Errorf("remote next steps:\n%s", steps)
	}

	if _, err := plan.RotateKey(context.Background(), "NOPE", out); err == nil || !strings.Contains(err.Error(), "no dataset") {
		t.Fatalf("a key no dataset uses: %v", err)
	}
}

// A key whose store is in holt's clone of a remote source cannot be
// rotated there: refused before any file is written or any key made.
func TestRotateKeyRefusesAStoreInASourceClone(t *testing.T) {
	state := t.TempDir()
	t.Setenv("HOLT_STATE_DIR", state)
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	me, pub, _ := dataset.Keygen()
	t.Setenv("HOLT_AGE_KEY", me)
	clone := filepath.Join(state, "sources", "example.com", "acme", "holt-workspaces")
	os.MkdirAll(clone, 0o700)
	// The clone as holt ws pull leaves it: a store holding the key, and a
	// dataset encrypted to it. Both are made elsewhere and copied in, as
	// holt writes into a clone no more.
	old, _, _ := dataset.Keygen()
	seeded := Plan{Group: "shop", Secrets: secrets.Config{
		Recipients: []string{pub},
		Backends:   map[string]secrets.BackendConfig{"team": {Type: "age", File: filepath.Join(t.TempDir(), "team.age")}},
		Values:     map[string]secrets.Value{"DATA_KEY": {From: "team"}},
	}}
	if err := seeded.Resolver().Set("DATA_KEY", "team", []byte(old)); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(seeded.Secrets.Backends["team"].File)
	os.WriteFile(filepath.Join(clone, "team.age"), data, 0o600)
	plain := filepath.Join(t.TempDir(), "dump.sql")
	os.WriteFile(plain, []byte("INSERT 1;\n"), 0o600)
	sum, err := dataset.Encrypt(plain, filepath.Join(clone, "dump.sql.age"), []byte(old))
	if err != nil {
		t.Fatal(err)
	}
	plan := Plan{
		Group: "shop",
		Secrets: secrets.Config{
			Recipients: []string{pub},
			Backends:   map[string]secrets.BackendConfig{"team": {Type: "age", File: filepath.Join(clone, "team.age")}},
			Values:     map[string]secrets.Value{"DATA_KEY": {From: "team"}},
		},
		Workspace: &workspace.Workspace{
			File:     filepath.Join(clone, "shop.yml"),
			Datasets: map[string]dataset.Dataset{"db": {URL: filepath.Join(clone, "dump.sql.age"), SHA256: sum, Key: "DATA_KEY", Run: "cat"}},
		},
	}
	before, _ := os.ReadFile(filepath.Join(clone, "team.age"))
	out := t.TempDir()
	if _, err := plan.RotateKey(context.Background(), "DATA_KEY", out); err == nil || !strings.Contains(err.Error(), "your own checkout") {
		t.Fatalf("rotate in a clone: %v", err)
	}
	if files, _ := os.ReadDir(out); len(files) != 0 {
		t.Fatalf("wrote %v before refusing", files)
	}
	if after, _ := os.ReadFile(filepath.Join(clone, "team.age")); string(after) != string(before) {
		t.Fatal("the store in the clone changed")
	}
}

// Another file's datasets count as sharing the key only when they read the
// same entry of the same store, whatever the secret is called there.
func TestRotateKeySharingByStoreAndEntry(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	_, pub, _ := dataset.Keygen()
	base, _ := filepath.EvalSymlinks(t.TempDir())
	web := filepath.Join(base, "web")
	repo(t, web, map[string]string{"README": "web"})
	wsDir := filepath.Join(cfg, "workspaces")
	os.MkdirAll(wsDir, 0o755)
	write := func(name, secretsYAML, key string) {
		os.WriteFile(filepath.Join(wsDir, name+".yml"), []byte(fmt.Sprintf("name: %s\nmembers:\n  web: { path: %s }\nsecrets:\n  recipients: [%s]\n%s\ndatasets:\n  db: { url: d.age, sha256: %s, key: %s, run: cat }\n", name, web, pub, secretsYAML, strings.Repeat("a", 64), key)), 0o644)
	}
	write("acme", "  backends:\n    team: { type: age, file: team.age }\n  values:\n    DATA_KEY: { from: team }", "DATA_KEY")
	real, _ := filepath.EvalSymlinks(wsDir) // macOS: /var is /private/var, as the loader names files
	acme, store := filepath.Join(real, "acme.yml"), filepath.Join(real, "team.age")

	// Same name, each in its own personal store: not shared.
	write("beta", "  values:\n    DATA_KEY: { from: age }", "DATA_KEY")
	if got, err := sharingKey(acme, store, "DATA_KEY"); err != nil || len(got) != 0 {
		t.Fatalf("a personal store of its own counted as shared: %v %v", got, err)
	}
	// Another name reading the same entry of the same file: shared.
	write("beta", "  backends:\n    acme-team: { type: age, file: team.age }\n  values:\n    DS_KEY: { from: \"acme-team:DATA_KEY\" }", "DS_KEY")
	if got, err := sharingKey(acme, store, "DATA_KEY"); err != nil || len(got) != 1 {
		t.Fatalf("the same entry under another name was missed: %v %v", got, err)
	}
}

// Rotation writes entry name: a from: reading another entry, or a kept copy
// that would keep serving the old key, is refused before anything is written.
func TestRotateKeyRefusesRefAndKeep(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	t.Setenv("HOLT_CONFIG_DIR", t.TempDir())
	ws := &workspace.Workspace{File: "/x/shop.yml", Datasets: map[string]dataset.Dataset{"db": {URL: "d.age", Key: "DATA_KEY", Run: "cat"}}}
	for v, want := range map[secrets.Value]string{
		{From: "team:dumps_key"}:    "reads entry dumps_key",
		{From: "team", Keep: "age"}: "keeps a copy",
	} {
		plan := Plan{Group: "shop", Workspace: ws, Secrets: secrets.Config{Values: map[string]secrets.Value{"DATA_KEY": v}}}
		if _, err := plan.RotateKey(context.Background(), "DATA_KEY", t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v", v, err)
		}
	}
}
