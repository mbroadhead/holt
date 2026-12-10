package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
)

const billing = `name: billing
envs:
  mock:
    intercept: { api.billing.example: billing-mock:8080 }
  sandbox:
    url: https://api.sandbox.billing.example
    egress: [api.sandbox.billing.example]
    credentials:
      BILLING_API_KEY:
        looks_like: '^test_'
        find: [ { command: echo test_123 } ]
  production:
    class: production
`

// uses: wires an integration environment in: url, credentials from a binding
// (or minted, or refused while unbound), egress into allow lists, and a mock
// through intercept.
func TestUses(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	team, _ := filepath.EvalSymlinks(t.TempDir())
	gitInit(t, filepath.Join(team, "web"))
	os.MkdirAll(filepath.Join(team, "integrations"), 0o755)
	os.WriteFile(filepath.Join(team, "integrations", "billing.yml"), []byte(billing), 0o644)
	os.WriteFile(filepath.Join(team, "integrations", "tax.yml"), []byte("name: tax\nenvs:\n  sandbox:\n    credentials:\n      TAX_TOKEN: { mint: make-token, revoke: drop-token }\n"), 0o644)
	os.WriteFile(filepath.Join(cfg, "config.yml"), []byte("workspace_dirs: ["+team+"]\n"), 0o644)
	load := func(body string) (*Workspace, error) {
		f := filepath.Join(team, "shop.yml")
		os.WriteFile(f, []byte("name: shop\nmembers:\n  web: { path: web, compose: { build: ., port: 80 } }\n"+body), 0o644)
		return Load(f)
	}

	ws, err := load("network: { default: { egress: deny } }\nuses: { billing: sandbox, tax: sandbox }\n")
	if err != nil {
		t.Fatal(err)
	}
	if ws.Members["web"].Compose.Env["BILLING_URL"] != "https://api.sandbox.billing.example" || ws.Members["web"].Env["BILLING_URL"] == "" {
		t.Fatalf("url env %+v", ws.Members["web"])
	}
	if e := ws.Network.Egress["web"]; e.Mode != "allow" || !slices.Equal(e.Allow, []string{"api.sandbox.billing.example"}) {
		t.Fatalf("egress %+v", e)
	}
	if !slices.Equal(ws.Unbound, []string{"billing sandbox BILLING_API_KEY"}) || ws.Secrets.Values["TAX_TOKEN"].Mint != "make-token" {
		t.Fatalf("unbound %q, secrets %+v", ws.Unbound, ws.Secrets.Values)
	}

	b := config.Bindings{}
	b.Set("billing", "sandbox", "BILLING_API_KEY", "keychain:billing")
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	if ws, err = load("uses: { billing: sandbox }\n"); err != nil {
		t.Fatal(err)
	}
	if v := ws.Secrets.Values["BILLING_API_KEY"]; v.From != "keychain:billing" || v.LooksLike != "^test_" || len(ws.Unbound) != 0 || ws.Network != nil {
		t.Fatalf("bound %+v %q %+v", v, ws.Unbound, ws.Network)
	}

	// Moving to the mock is one word, and the network follows.
	if ws, err = load("uses: { billing: mock }\n"); err != nil {
		t.Fatal(err)
	}
	if i := ws.Network.Intercept["api.billing.example"]; i.To != "billing-mock" || i.Port != 8080 || ws.Network.For("web").Mode != "open" {
		t.Fatalf("mock %+v", ws.Network)
	}

	for body, want := range map[string]string{
		"uses: { billing: production }\n": "production",
		"uses: { billing: staging }\n":    `no env "staging"`,
		"uses: { nope: sandbox }\n":       `no integration "nope"`,
	} {
		if _, err := load(body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}

	reg, err := Integrations()
	if err != nil || len(reg) != 2 {
		t.Fatal(reg, err)
	}
	if s := Match(reg, "api.billing.example"); s == nil || s.Name != "billing" {
		t.Fatalf("intercept host: %v", s)
	}
	if Match(reg, "telemetry.example") != nil {
		t.Fatal("matched an unknown host")
	}
	os.WriteFile(filepath.Join(team, "integrations", "bad.yml"), []byte("name: bad\nenvs:\n  x:\n    credentials:\n      K: { find: [ { command: a, keychain: { service: b } } ] }\n"), 0o644)
	if _, err := Integrations(); err == nil || !strings.Contains(err.Error(), "name one of") {
		t.Fatalf("two lookups in one: %v", err)
	}
}
