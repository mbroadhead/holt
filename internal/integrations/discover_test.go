package integrations

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/workspace"
)

func TestDiscover(t *testing.T) {
	// A fake op: one item tagged holt:billing-sandbox, with a concealed field.
	bin := t.TempDir()
	op := `#!/bin/sh
case "$1 $2" in
  "item list") [ "$4" = holt:billing-sandbox ] && echo '[{"id":"abc","vault":{"name":"Dev"}}]' || echo '[]' ;;
  "item get") echo '{"fields":[{"type":"STRING","reference":"op://Dev/abc/username"},{"type":"CONCEALED","reference":"op://Dev/abc/credential"}]}' ;;
  "read --no-newline") [ "$3" = op://Dev/abc/credential ] && printf test_secret ;;
esac
`
	os.WriteFile(filepath.Join(bin, "op"), []byte(op), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	cred := func(looks string, find ...workspace.Lookup) workspace.Credential {
		return workspace.Credential{LooksLike: looks, Find: find}
	}
	tag := func(t string) workspace.Lookup {
		l := workspace.Lookup{}
		l.OnePassword = &struct {
			Tag string `yaml:"tag"`
		}{t}
		return l
	}
	reg := map[string]*workspace.Integration{
		"billing": {Name: "billing", Envs: map[string]workspace.IntegrationEnv{
			"sandbox":    {Credentials: map[string]workspace.Credential{"BILLING_API_KEY": cred("^test_", tag("holt:nope"), tag("holt:billing-sandbox"))}},
			"production": {Class: "production", Credentials: map[string]workspace.Credential{"LIVE": cred("", workspace.Lookup{Command: "echo live"})}},
		}},
		"ship": {Name: "ship", Envs: map[string]workspace.IntegrationEnv{
			"sandbox": {Credentials: map[string]workspace.Credential{
				"SHIP_KEY":  cred("^test_", workspace.Lookup{Command: "printf sk_%s_1 live"}),
				"SHIP_USER": cred("", workspace.Lookup{Command: "true"}),
				"SHIP_TOK":  {Mint: "mint-it"},
			}},
		}},
	}
	b := config.Bindings{}
	rs, err := Discover(context.Background(), reg, nil, b, true)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Result{}
	for _, r := range rs {
		got[r.Var] = r
	}
	if len(rs) != 4 || got["LIVE"].Var != "" {
		t.Fatalf("production looked up, or results missing: %+v", rs)
	}
	if r := got["BILLING_API_KEY"]; r.From != "1password:op://Dev/abc/credential" || !strings.Contains(r.Where, `vault "Dev"`) || !r.Bindable() {
		t.Fatalf("1password: %+v", r)
	}
	if r := got["SHIP_KEY"]; r.Refused == "" || r.Bindable() || strings.Contains(r.Refused+r.Where, "sk_live_1") {
		t.Fatalf("a live key: %+v", r)
	}
	if r := got["SHIP_USER"]; r.From != "" || r.Mint {
		t.Fatalf("a command printing nothing: %+v", r)
	}
	if r := got["SHIP_TOK"]; !r.Mint {
		t.Fatalf("mint: %+v", r)
	}

	// Bound already: not offered again.
	b.Set("billing", "sandbox", "BILLING_API_KEY", "1password:op://Dev/abc/credential")
	rs, _ = Discover(context.Background(), reg, []string{"billing"}, b, true)
	if len(rs) != 1 || rs[0].Bindable() {
		t.Fatalf("rebind offered: %+v", rs)
	}
}

// A refused value does not stop the lookups after it; command lookups wait
// for a person; a gcp lookup's project carries into the binding.
func TestDiscoverOrderCommandsAndProject(t *testing.T) {
	bin := t.TempDir()
	gcloud := `#!/bin/sh
case "$*" in
  *"secrets list"*"--project=billing-dev"*) echo projects/123/secrets/billing-key ;;
  *"versions access latest --secret=projects/billing-dev/secrets/billing-key"*) echo '{"name":"projects/123/secrets/billing-key/versions/3","payload":{"data":"dGVzdF9r"}}' ;;
  *) exit 1 ;;
esac
`
	os.WriteFile(filepath.Join(bin, "gcloud"), []byte(gcloud), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gcp := workspace.Lookup{}
	gcp.GCP = &struct {
		Label   string `yaml:"label"`
		Project string `yaml:"project"`
	}{"team=billing", "billing-dev"}
	reg := map[string]*workspace.Integration{"ship": {Name: "ship", Envs: map[string]workspace.IntegrationEnv{"sandbox": {Credentials: map[string]workspace.Credential{
		"KEY": {LooksLike: "^test_", Find: []workspace.Lookup{{Command: "printf live_1"}, {Command: "printf test_2"}}},
		"GCP": {LooksLike: "^test_", Find: []workspace.Lookup{gcp}},
	}}}}}
	rs, err := Discover(context.Background(), reg, nil, config.Bindings{}, true)
	if err != nil || len(rs) != 2 {
		t.Fatal(rs, err)
	}
	if r := rs[1]; r.Var != "KEY" || r.From != "command:printf test_2" || r.Refused != "" {
		t.Fatalf("later lookup not tried: %+v", r)
	}
	if r := rs[0]; r.From != "gcp:projects/billing-dev/secrets/billing-key" || r.Refused != "" {
		t.Fatalf("gcp project: %+v", r)
	}
	if rs, _ = Discover(context.Background(), reg, nil, config.Bindings{}, false); !rs[1].Skipped || rs[1].From != "" {
		t.Fatalf("command ran without a person: %+v", rs[1])
	}
	if got := Commands(reg, nil); len(got) != 2 {
		t.Fatalf("commands %q", got)
	}
}
