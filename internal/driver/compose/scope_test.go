package compose

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

func TestScopeRenamesAComponent(t *testing.T) {
	doc := map[string]any{
		"services": map[string]any{
			"app": map[string]any{
				"build":      map[string]any{"context": "/src"},
				"depends_on": map[string]any{"db": map[string]any{"condition": "service_healthy"}},
				"volumes":    []any{map[string]any{"type": "volume", "source": "data", "target": "/data"}},
				"networks":   map[string]any{"default": nil, "back": nil},
				"ports":      []any{map[string]any{"target": int64(80)}},
			},
			"db": map[string]any{"image": "postgres", "networks": map[string]any{"default": nil}},
		},
		"volumes":  map[string]any{"data": map[string]any{"name": "x_data"}},
		"networks": map[string]any{"default": map[string]any{"name": "x_default"}, "back": nil},
	}
	err := scope(doc, driver.Component{Name: "files", Env: map[string]string{"API": "http://api"}, Expose: map[string][]int{"app": {22, 80}}, Image: "files:1.2"})
	if err != nil {
		t.Fatal(err)
	}
	svcs := doc["services"].(map[string]any)
	app := svcs["files--app"].(map[string]any)
	if _, ok := svcs["app"]; ok {
		t.Fatal("unscoped service left")
	}
	if app["image"] != "files:1.2" || app["build"] != nil {
		t.Fatalf("image binding: %v", app)
	}
	if _, ok := app["depends_on"].(map[string]any)["files--db"]; !ok {
		t.Fatalf("depends_on %v", app["depends_on"])
	}
	if src := app["volumes"].([]any)[0].(map[string]any)["source"]; src != "files--data" {
		t.Fatalf("volume %v", src)
	}
	nets := app["networks"].(map[string]any)
	if _, ok := nets["files--back"]; !ok || nets["c-files"].(map[string]any)["aliases"].([]string)[0] != "app" {
		t.Fatalf("networks %v", nets)
	}
	if ports := app["ports"].([]any); len(ports) != 2 || ports[1].(map[string]any)["target"] != int64(22) {
		t.Fatalf("ports %v", ports)
	}
	if app["environment"].(map[string]any)["API"] != "http://api" {
		t.Fatalf("env %v", app["environment"])
	}
	if _, ok := doc["volumes"].(map[string]any)["files--data"]; !ok {
		t.Fatalf("volumes %v", doc["volumes"])
	}
	if _, ok := doc["networks"].(map[string]any)["default"]; ok {
		t.Fatal("the component's default network is kept; its services belong on the instance's")
	}
	if err := scope(map[string]any{"services": map[string]any{"a": map[string]any{"image": "x"}}}, driver.Component{Name: "c", Image: "y"}); err == nil {
		t.Fatal("an image binding with nothing that builds")
	}
}

func TestSealedPolicyAliasesAndRelays(t *testing.T) {
	inst := &registry.Instance{Name: "m", Project: "m", Ports: map[string]int{"files--sftp": 40001, "files--db": 40002}}
	doc := map[string]any{"services": map[string]any{
		"files--sftp": map[string]any{"image": "sftp"},
		"files--db":   map[string]any{"image": "postgres"},
		"web":         map[string]any{"image": "web"},
	}}
	nw := &driver.Network{
		Egress: map[string]driver.Egress{"files--sftp": {Mode: "deny"}, "files--db": {Mode: "deny"}, "web": {Mode: "deny"}},
		Links:  [][2]string{{"files--sftp", "files--db"}, {"web", "files--sftp"}},
		Alias:  map[string]string{"files--sftp": "sftp", "files--db": "db"},
		Relays: map[string]driver.Relay{"api": {Port: 41000, Consumers: []string{"web"}}},
	}
	applyPolicy(doc, inst, nw, map[string][]gate{"files--sftp": {{host: 40001, target: 22}}, "files--db": nil, "web": nil}, map[string]string{})
	out, _ := yaml.Marshal(doc)
	svcs := doc["services"].(map[string]any)
	sftp := svcs["files--sftp"].(map[string]any)["networks"].(map[string]any)
	if a := sftp["link-files--db--files--sftp"]; a == nil || a.(map[string]any)["aliases"].([]string)[0] != "sftp" {
		t.Fatalf("alias in the component:\n%s", out)
	}
	if a := sftp["ingress-files--sftp"]; a == nil || a.(map[string]any)["aliases"].([]string)[0] != "sftp" {
		t.Fatalf("no alias on its own network, so it cannot reach itself by name:\n%s", out)
	}
	if a := sftp["link-files--sftp--web"]; a != nil {
		t.Fatalf("alias outside the component:\n%s", out)
	}
	relay, ok := svcs["relay-api"].(map[string]any)
	if !ok || !strings.Contains(strings.Join(relay["command"].([]string), " "), "TCP:host.docker.internal:41000") {
		t.Fatalf("relay:\n%s", out)
	}
	if nets := relay["networks"].([]string); len(nets) != 2 || nets[0] != "link-relay-api--web" || nets[1] != "pub-relay-api" {
		t.Fatalf("relay networks %v", nets)
	}
	if web := svcs["web"].(map[string]any)["networks"].([]string); !strings.Contains(strings.Join(web, ","), "link-relay-api--web") {
		t.Fatalf("web networks %v", web)
	}
}

// Aliases a compose file declares, such as a mock answering as a real host,
// survive a policy on every network that stays inside the instance.
func TestPolicyKeepsDeclaredAliases(t *testing.T) {
	aliasesOn := func(doc map[string]any, svc, net string) []string {
		nets, ok := doc["services"].(map[string]any)[svc].(map[string]any)["networks"].(map[string]any)
		if !ok {
			return nil
		}
		opts, _ := nets[net].(map[string]any)
		as, _ := opts["aliases"].([]string)
		return as
	}
	has := func(as []string, a string) bool { return strings.Contains(","+strings.Join(as, ",")+",", ","+a+",") }
	run := func(nw *driver.Network) (map[string]any, string) {
		doc := map[string]any{"services": map[string]any{
			"mock": map[string]any{"image": "caddy", "networks": map[string]any{
				"default": map[string]any{"aliases": []any{"api.payments.example", "m"}},
				"back":    nil,
			}},
			"app": map[string]any{"image": "app"},
		}}
		applyPolicy(doc, &registry.Instance{Name: "i", Project: "i", Ports: map[string]int{}}, nw,
			map[string][]gate{"mock": nil, "app": nil}, map[string]string{})
		out, _ := yaml.Marshal(doc)
		return doc, string(out)
	}

	// Mesh: everyone reaches the mock by its declared name.
	doc, out := run(&driver.Network{Egress: map[string]driver.Egress{"mock": {Mode: "deny"}, "app": {Mode: "deny"}}})
	for _, n := range []string{"mesh", "ingress-mock"} {
		if !has(aliasesOn(doc, "mock", n), "api.payments.example") {
			t.Fatalf("no declared alias on %s:\n%s", n, out)
		}
	}

	// Links: only the linked peer; holt's own bare name (m) keeps to its own rules.
	doc, out = run(&driver.Network{
		Egress: map[string]driver.Egress{"mock": {Mode: "deny"}, "app": {Mode: "deny"}},
		Links:  [][2]string{{"app", "mock"}},
		Alias:  map[string]string{"mock": "m"},
	})
	link := aliasesOn(doc, "mock", linkNet([2]string{"app", "mock"}))
	if !has(link, "api.payments.example") || has(link, "m") {
		t.Fatalf("link aliases %v:\n%s", link, out)
	}

	// Never on the way out: not on its proxy's network, nor on outside.
	doc, out = run(&driver.Network{Egress: map[string]driver.Egress{
		"mock": {Mode: "allow", Allow: []string{"api.payments.example"}}, "app": {Mode: "open"},
	}})
	if as := aliasesOn(doc, "mock", "egress-mock"); len(as) != 0 {
		t.Fatalf("alias on the egress network %v:\n%s", as, out)
	}
	if !has(aliasesOn(doc, "mock", "mesh"), "api.payments.example") {
		t.Fatalf("no alias on mesh with allow egress:\n%s", out)
	}
	doc, out = run(&driver.Network{Egress: map[string]driver.Egress{"mock": {Mode: "open"}, "app": {Mode: "deny"}}})
	if as := aliasesOn(doc, "mock", outside); len(as) != 0 {
		t.Fatalf("alias on outside %v:\n%s", as, out)
	}
}

func TestNamedSetupProjectsNeverCollide(t *testing.T) {
	inst := &registry.Instance{Name: "ci-myapp"}
	if got := Project(inst); got != "holt-ci-myapp" {
		t.Fatalf("default: %s", got)
	}
	t.Setenv("HOLT_SETUP", "ci")
	if got := Project(&registry.Instance{Name: "myapp"}); got != "holt_ci_myapp" {
		t.Fatalf("setup ci: %s", got)
	}
	if registry.CheckSetup("ci") != nil || registry.CheckSetup("a_b") == nil || registry.CheckSetup("CI") == nil {
		t.Fatal("CheckSetup")
	}
}
