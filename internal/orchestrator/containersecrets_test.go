package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/secrets"
)

// marketWithSecrets is market with a secret of the scenario's, one of the
// platform repo's (so its components'), and one of shop's, which runs as a
// compose: app.
func marketWithSecrets(t *testing.T) (platform, shopDir string) {
	t.Helper()
	platform, shopDir = market(t, "")
	add := func(path, text string) {
		data, _ := os.ReadFile(path)
		if err := os.WriteFile(path, append(data, text...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	add(filepath.Join(platform, "holt.yml"), "secrets: { values: { FILES_KEY: {} } }\n")
	os.WriteFile(filepath.Join(platform, "holt.local.yml"), []byte("secrets: { values: { FILES_KEY: { value: files-secret } } }\n"), 0o644)
	data, _ := os.ReadFile(filepath.Join(platform, "holt.yml"))
	os.WriteFile(filepath.Join(platform, "holt.yml"), []byte(strings.Replace(string(data), "    compose: [files/compose.yml]\n", "    compose: [files/compose.yml]\n    secrets_env: true\n", 1)), 0o644)
	os.WriteFile(filepath.Join(shopDir, "holt.local.yml"), []byte("secrets: { values: { SHOP_KEY: { value: shop-secret } } }\n"), 0o644)
	keyFile := filepath.Join(t.TempDir(), "market_key")
	os.WriteFile(keyFile, []byte("market-secret"), 0o600)
	ws := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml")
	data, _ = os.ReadFile(ws)
	s := strings.Replace(string(data), "  web: { from: shop }\n", "  web: { from: shop, compose: { build: ., port: 3000 } }\n", 1)
	s += "secrets: { values: { MARKET_KEY: { from: \"file:" + keyFile + "\" } } }\n"
	os.WriteFile(ws, []byte(s), 0o644)
	return platform, shopDir
}

func TestEachContainerGetsOnlyItsOwnSecrets(t *testing.T) {
	_, shopDir := marketWithSecrets(t)
	plan, err := Resolve(shopDir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Delivery{
		"files--db":   {Names: []string{"FILES_KEY", "MARKET_KEY"}, Env: true},
		"files--sftp": {Names: []string{"FILES_KEY", "MARKET_KEY"}, Env: true},
		"web":         {Names: []string{"MARKET_KEY", "SHOP_KEY"}},
	}
	if len(plan.Deliver) != len(want) {
		t.Fatalf("deliver %+v", plan.Deliver)
	}
	for c, d := range want {
		if got := plan.Deliver[c]; !slices.Equal(got.Names, d.Names) || got.Env != d.Env {
			t.Fatalf("%s gets %+v, want %+v", c, got, d)
		}
	}
	// api is a host process: nothing is delivered to it.
	g := Grants(plan)
	for _, s := range []string{"secret FILES_KEY to files--sftp", "secret MARKET_KEY to web", "secret SHOP_KEY to web"} {
		if !slices.Contains(g, s) {
			t.Fatalf("grants %v lack %q", g, s)
		}
	}
	for _, s := range g {
		if strings.HasPrefix(s, "secret SHOP_KEY to files") || strings.HasPrefix(s, "secret FILES_KEY to web") {
			t.Fatalf("grant %q: a container gets another component's secret", s)
		}
	}
}

func TestUpDeliversSecretFilesAndDownRemovesThem(t *testing.T) {
	_, shopDir := marketWithSecrets(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f, Router: newOrch().Router}
	ctx := context.Background()
	inst, _, err := o.Up(ctx, shopDir)
	if err != nil {
		t.Fatal(err)
	}
	dir := SecretsDir(inst.Name)
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("secrets dir %v %v", fi, err)
	}
	for name, val := range map[string]string{"FILES_KEY": "files-secret", "MARKET_KEY": "market-secret", "SHOP_KEY": "shop-secret"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != val {
			t.Fatalf("%s: %q %v", name, data, err)
		}
	}
	d := f.secrets["files--sftp"]
	if !d.Env || len(d.Files) != 2 || d.Files["FILES_KEY"] != filepath.Join(dir, "FILES_KEY") {
		t.Fatalf("delivery %+v", d)
	}
	if _, ok := f.secrets["web"].Files["FILES_KEY"]; ok {
		t.Fatal("web got files' secret")
	}
	log, err := secrets.ReadAudit(registry.StateDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var fors []string
	for _, e := range log {
		fors = append(fors, e.Secret+" for "+e.For)
	}
	for _, s := range []string{"FILES_KEY for container files--db, files--sftp", "MARKET_KEY for container files--db, files--sftp, web"} {
		if !slices.Contains(fors, s) {
			t.Fatalf("audit %v lacks %q", fors, s)
		}
	}

	// A secret no container gets any more leaves the dir.
	os.WriteFile(filepath.Join(dir, "GONE"), []byte("x"), 0o644)
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "GONE")); !os.IsNotExist(err) {
		t.Fatalf("stale secret file: %v", err)
	}
	if _, err := o.Down(ctx, Target{Dir: shopDir}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("holt down left %s: %v", dir, err)
	}
}

func TestDeliveringToANewContainerNeedsAPerson(t *testing.T) {
	_, shopDir := marketWithSecrets(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}, Router: newOrch().Router}
	if _, _, err := o.Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
	platform := filepath.Join(filepath.Dir(shopDir), "platform")
	compose := filepath.Join(platform, "files", "compose.yml")
	os.WriteFile(compose, []byte("services:\n  sftp: { image: atmoz/sftp }\n  db: { image: postgres }\n  sidecar: { image: busybox }\n"), 0o644)
	Confirm = nil
	_, _, err := o.Up(context.Background(), shopDir)
	if err == nil || !strings.Contains(err.Error(), "secret FILES_KEY to files--sidecar") {
		t.Fatalf("got %v", err)
	}
}

func TestSecretsEnvWithoutContainersIsRefused(t *testing.T) {
	main, _ := setup(t)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("secrets_env: true\n"), 0o644)
	if _, err := Resolve(main); err == nil || !strings.Contains(err.Error(), "secrets_env") {
		t.Fatalf("got %v", err)
	}
	// A host-process component of a scenario has no container either.
	_, shopDir := market(t, "")
	data, _ := os.ReadFile(filepath.Join(shopDir, "holt.yml"))
	os.WriteFile(filepath.Join(shopDir, "holt.yml"), append(data, "secrets_env: true\n"...), 0o644)
	if _, err := Resolve(shopDir); err == nil || !strings.Contains(err.Error(), "member web: secrets_env") {
		t.Fatalf("got %v", err)
	}
}

func TestConflictingSecretDefinitionsAreRefused(t *testing.T) {
	// Two components of one repo define FILES_KEY alike: fine.
	platform, shopDir := marketWithSecrets(t)
	if _, err := Resolve(shopDir); err != nil {
		t.Fatal(err)
	}
	// Another member defines it differently.
	os.WriteFile(filepath.Join(shopDir, "holt.local.yml"), []byte("secrets: { values: { SHOP_KEY: { value: shop-secret }, FILES_KEY: { value: other } } }\n"), 0o644)
	_, err := Resolve(shopDir)
	if err == nil || !strings.Contains(err.Error(), "member files and member web both define secret FILES_KEY, differently") {
		t.Fatalf("member against member: %v", err)
	}
	// A member redefining the workspace file's secret.
	os.WriteFile(filepath.Join(shopDir, "holt.local.yml"), []byte("secrets: { values: { SHOP_KEY: { value: shop-secret } } }\n"), 0o644)
	os.WriteFile(filepath.Join(platform, "holt.local.yml"), []byte("secrets: { values: { FILES_KEY: { value: files-secret }, MARKET_KEY: { value: mine } } }\n"), 0o644)
	_, err = Resolve(shopDir)
	if err == nil || !strings.Contains(err.Error(), "the workspace file and member api both define secret MARKET_KEY") {
		t.Fatalf("member against workspace: %v", err)
	}
}
