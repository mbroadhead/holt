package envgen

import (
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/registry"
)

func TestEnvironDropsInheritedKeysVarsSet(t *testing.T) {
	t.Setenv("DB_PORT", "5432")
	env := Environ([]Var{{Key: "DB_PORT", Value: "20001"}})
	var got []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "DB_PORT=") {
			got = append(got, kv)
		}
	}
	if !slices.Equal(got, []string{"DB_PORT=20001"}) {
		t.Fatalf("DB_PORT entries = %v, want only holt's", got)
	}
}

// A route's hostname is in the env only while a router serves it.
func TestRouteHostOnlyWithARouter(t *testing.T) {
	inst := &registry.Instance{Name: "myapp", Project: "myapp", Main: true, Routes: map[string]string{"mail-ui": "mail"}, Ports: map[string]int{"web": 1, "mail": 2}}
	for mode, want := range map[string]bool{"on": true, "off": false} {
		t.Setenv("HOLT_ROUTER", mode)
		vars, err := Build(inst, nil, catalog.Preset{})
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(vars, Var{"HOLT_ROUTE_MAIL_UI", "mail-ui.myapp.localhost"}); got != want {
			t.Errorf("router %s: %v", mode, vars)
		}
	}
}
