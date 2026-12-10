package services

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
	reg := map[string]*workspace.Service{
		"billing": {Name: "billing", Envs: map[string]workspace.ServiceEnv{
			"sandbox":    {Credentials: map[string]workspace.Credential{"BILLING_API_KEY": cred("^test_", tag("holt:nope"), tag("holt:billing-sandbox"))}},
			"production": {Class: "production", Credentials: map[string]workspace.Credential{"LIVE": cred("", workspace.Lookup{Command: "echo live"})}},
		}},
		"ship": {Name: "ship", Envs: map[string]workspace.ServiceEnv{
			"sandbox": {Credentials: map[string]workspace.Credential{
				"SHIP_KEY":  cred("^test_", workspace.Lookup{Command: "printf sk_%s_1 live"}),
				"SHIP_USER": cred("", workspace.Lookup{Command: "true"}),
				"SHIP_TOK":  {Mint: "mint-it"},
			}},
		}},
	}
	b := config.Bindings{}
	rs, err := Discover(context.Background(), reg, nil, b)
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
	rs, _ = Discover(context.Background(), reg, []string{"billing"}, b)
	if len(rs) != 1 || rs[0].Bindable() {
		t.Fatalf("rebind offered: %+v", rs)
	}
}
