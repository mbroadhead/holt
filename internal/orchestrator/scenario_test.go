package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/registry"
)

// A platform repo of two components, api (a host process) and files (an
// sftp server in compose), and a shop repo whose web needs both.
func market(t *testing.T, network string) (platform, shopDir string) {
	t.Helper()
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	Confirm = func(string) bool { return true }
	t.Cleanup(func() { Confirm = nil })
	base, _ := filepath.EvalSymlinks(t.TempDir())
	platform, shopDir = filepath.Join(base, "platform"), filepath.Join(base, "shop")
	repo(t, platform, map[string]string{
		"holt.yml": `components:
  api:
    processes: { web: "serve --port $PORT", events: "events --port $PORT_EVENTS" }
    provides:
      http: { process: web }
      events: { process: events, kind: ws }
  files:
    compose: [files/compose.yml]
    provides:
      sftp: { service: sftp, port: 22 }
`,
		"files/compose.yml": "services:\n  sftp: { image: atmoz/sftp }\n  db: { image: postgres }\n",
	})
	repo(t, shopDir, map[string]string{"holt.yml": `processes: { web: "rails s" }
needs:
  API_URL: { kind: http }
  FILES: { kind: sftp }
  EVENTS: { kind: ws, optional: true }
`})
	dir := filepath.Join(cfg, "workspaces")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "repos.yml"), []byte(fmt.Sprintf("platform: { path: %s }\nshop: { path: %s }\n", platform, shopDir)), 0o644)
	os.WriteFile(filepath.Join(dir, "market.yml"), []byte(`scenario: market
components:
  api: { from: platform/api }
  files: { from: platform/files }
  web: { from: shop }
wire:
  web.API_URL: api.http
  web.FILES: files.sftp
`+network), 0o644)
	return platform, shopDir
}

func TestScenarioWiresComponents(t *testing.T) {
	_, shopDir := market(t, "")
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f, Router: newOrch().Router}
	inst, _, err := o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Name != "market" || !inst.Scoped || len(inst.Wires) != 2 {
		t.Fatalf("instance %+v", inst)
	}
	// Each component's compose services are its own.
	if got := slices.Sorted(func(yield func(string) bool) {
		for k := range inst.Compose {
			if !yield(k) {
				return
			}
		}
	}); !slices.Equal(got, []string{"files--db", "files--sftp"}) {
		t.Fatalf("compose services %v", got)
	}
	if !slices.Equal(inst.Compose["files--sftp"], []int{22}) {
		t.Fatalf("sftp ports %v: its output's port is published", inst.Compose["files--sftp"])
	}
	e := envMap(t, shopDir)
	if e["API_URL"] != fmt.Sprintf("http://127.0.0.1:%d", inst.Ports["api"]) {
		t.Fatalf("API_URL %q, api port %d", e["API_URL"], inst.Ports["api"])
	}
	if e["FILES"] != fmt.Sprintf("sftp://127.0.0.1:%d", inst.Ports["files--sftp"]) {
		t.Fatalf("FILES %q", e["FILES"])
	}
	if _, ok := e["EVENTS"]; ok {
		t.Fatal("an optional need nothing wires is set")
	}
	// api's second output gets a port of its own.
	if p := inst.Ports["api:events"]; p == 0 {
		t.Fatalf("ports %v", inst.Ports)
	}
	if len(f.comps) != 1 || f.comps[0].Name != "files" || !slices.Equal(f.comps[0].Expose["sftp"], []int{22}) {
		t.Fatalf("components %+v", f.comps)
	}
	if inst.Members["api"].Component != "api" || inst.Members["web"].Component != "shop" {
		t.Fatalf("members %+v", inst.Members)
	}
}

func TestScenarioChecksWires(t *testing.T) {
	for _, c := range []struct{ wire, want string }{
		{"", "does not wire web.API_URL"},
		{"  web.API_URL: files.sftp\n", "it needs http, and files.sftp is sftp"},
		{"  web.NOPE: api.http\n", "component web needs API_URL, EVENTS, FILES, not NOPE"},
		{"  web.API_URL: api.grpc\n", "api provides events, http"},
	} {
		_, shopDir := market(t, "")
		file := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml")
		data, _ := os.ReadFile(file)
		s := strings.Replace(string(data), "  web.API_URL: api.http\n", c.wire, 1)
		os.WriteFile(file, []byte(s), 0o644)
		_, err := Resolve(shopDir)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("wire %q: %v, want %q", c.wire, err, c.want)
		}
	}
}

func TestSealedScenarioLinksOnlyWhatIsWired(t *testing.T) {
	_, shopDir := market(t, "network: sealed\n")
	os.WriteFile(filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml"), []byte(`scenario: market
components:
  api: { from: platform/api }
  files: { from: platform/files }
  web: { from: shop, compose: { build: ., port: 3000 } }
wire:
  web.API_URL: api.http
  web.FILES: files.sftp
network: sealed
`), 0o644)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f, Router: newOrch().Router}
	inst, _, err := o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	nw := f.network
	if !inst.Sealed || nw == nil {
		t.Fatalf("sealed %v, network %+v", inst.Sealed, nw)
	}
	has := func(a, b string) bool {
		return slices.Contains(nw.Links, [2]string{a, b}) || slices.Contains(nw.Links, [2]string{b, a})
	}
	if !has("files--db", "files--sftp") || !has("web", "files--sftp") || has("web", "files--db") {
		t.Fatalf("links %v", nw.Links)
	}
	if nw.Alias["files--db"] != "db" {
		t.Fatalf("alias %v", nw.Alias)
	}
	// web, a container, reaches api, a host process, through a relay.
	r := nw.Relays["api"]
	if !slices.Equal(r.Consumers, []string{"web"}) || r.Port != inst.Ports["api"] {
		t.Fatalf("relays %+v", nw.Relays)
	}
	var app map[string]string
	for _, a := range f.apps {
		if a.Name == "web" {
			app = a.Env
		}
	}
	if app["API_URL"] != fmt.Sprintf("http://relay-api:%d", inst.Ports["api"]) || app["FILES"] != "sftp://files--sftp:22" {
		t.Fatalf("app env %v", app)
	}
	if nw.Egress["files--sftp"].Mode != "deny" {
		t.Fatalf("egress %v", nw.Egress)
	}
	_ = registry.Wire{}
}

func TestCaptureScenario(t *testing.T) {
	_, shopDir := market(t, "")
	file := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml")
	scenario := `scenario: market
components:
  api: { from: platform/api }
  files: { from: platform/files }
  web: { from: shop, compose: { build: ., port: 3000 } }
wire:
  web.API_URL: api.http
  web.FILES: files.sftp
`
	os.WriteFile(file, []byte(scenario+"network: capture\n"), 0o644)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f, Router: newOrch().Router}
	inst, _, err := o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	if nw := f.network; nw == nil || nw.Capture == nil || len(nw.Capture.Forward) != 0 || !inst.Sealed || !strings.HasPrefix(inst.Policy["capture"], "refuse") {
		t.Fatalf("network %+v, policy %v", f.network, inst.Policy)
	}
	// Intercept targets a scenario's containers by their scoped names.
	os.WriteFile(file, []byte(scenario+"network:\n  default: { egress: deny }\n  intercept:\n    sftp.example: files--sftp:22\n"), 0o644)
	if _, _, err := o.Up(context.Background(), shopDir); err != nil || len(f.network.Intercept) != 1 {
		t.Fatalf("intercept %v %+v", err, f.network)
	}
	// Forwarding would carry production data to the real host.
	os.WriteFile(file, []byte(scenario+"data: { class: production }\nnetwork:\n  default: { egress: deny }\n  capture: forward\n"), 0o644)
	if _, err := Resolve(shopDir); err == nil || !strings.Contains(err.Error(), "production") {
		t.Fatalf("capture forward with production data: %v", err)
	}
}
