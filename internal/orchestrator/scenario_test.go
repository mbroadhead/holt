package orchestrator

import (
	"context"
	"crypto/sha256"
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

// A scenario loads datasets as a workspace does, in the component in: names.
func TestScenarioLoadsDatasets(t *testing.T) {
	dump := filepath.Join(t.TempDir(), "dump.sql")
	os.WriteFile(dump, []byte("rows\n"), 0o644)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("rows\n")))
	_, shopDir := market(t, fmt.Sprintf("datasets:\n  seed: { url: %s, sha256: %s, in: web, run: \"cat > seeded.txt\" }\n", dump, sum))
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f, Router: newOrch().Router}
	if _, _, err := o.Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(shopDir, "seeded.txt")); string(got) != "rows\n" {
		t.Fatalf("dataset loaded %q", got)
	}
}

// A repo in two scenarios comes up in the one holt up names, and the
// checkout's later commands act on that instance.
func TestUpNamesOneOfSeveralScenarios(t *testing.T) {
	_, shopDir := market(t, "")
	dir := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces")
	os.WriteFile(filepath.Join(dir, "solo.yml"), []byte("scenario: solo\ncomponents:\n  web: { from: shop }\n"), 0o644)
	repo(t, shopDir, map[string]string{"holt.yml": "processes: { web: \"rails s\" }\nneeds:\n  API_URL: { kind: http, optional: true }\n"})
	os.WriteFile(filepath.Join(dir, "market.yml"), []byte("scenario: market\ncomponents:\n  api: { from: platform/api }\n  web: { from: shop }\nwire:\n  web.API_URL: api.http\n"), 0o644)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}, Router: newOrch().Router}
	if _, _, err := o.Up(context.Background(), shopDir); err == nil || !strings.Contains(err.Error(), "holt up <name>") {
		t.Fatalf("up without a name: %v", err)
	}
	inst, _, err := o.UpWith(context.Background(), shopDir, UpOptions{Scenario: "solo"})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Name != "solo" {
		t.Fatalf("instance %s", inst.Name)
	}
	if e := envMap(t, shopDir); e["HOLT_WORKSPACE"] != "solo" {
		t.Fatalf("the checkout's env is of %q", e["HOLT_WORKSPACE"])
	}
	// The checkout now focuses solo, so a plain up and its other commands mean it.
	if again, _, err := o.Up(context.Background(), shopDir); err != nil || again.Name != "solo" {
		t.Fatalf("plain up after naming one: %v %v", again, err)
	}
	if plan, err := Resolve(shopDir); err != nil || plan.Workspace.Name != "solo" {
		t.Fatalf("resolve in the checkout: %v", err)
	}
	if plan, err := ResolveFor(Target{Instance: "solo"}); err != nil || plan.Workspace.Name != "solo" {
		t.Fatalf("resolve for the instance: %v", err)
	}
}

// A repo with no holt.yml is a component whose compose files and outputs
// the scenario file brings, from beside itself.
func TestScenarioBringsAComponentsCompose(t *testing.T) {
	_, shopDir := market(t, "")
	legacy := filepath.Join(filepath.Dir(shopDir), "legacy")
	repo(t, legacy, map[string]string{"index.php": "<?php\n"})
	dir := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces")
	os.MkdirAll(filepath.Join(dir, "legacy"), 0o755)
	os.WriteFile(filepath.Join(dir, "legacy", "compose.yml"), []byte("services:\n  app: { image: php }\n  db: { image: mysql }\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "repos.yml"), []byte(fmt.Sprintf("shop: { path: %s }\nlegacy: { path: %s }\n", shopDir, legacy)), 0o644)
	os.Remove(filepath.Join(dir, "market.yml"))
	os.WriteFile(filepath.Join(dir, "old.yml"), []byte(`scenario: old
components:
  web: { from: shop }
  legacy:
    from: legacy
    compose_files: [legacy/compose.yml]
    provides: { http: { service: app, port: 80 } }
wire:
  web.API_URL: legacy.http
`), 0o644)
	repo(t, shopDir, map[string]string{"holt.yml": "processes: { web: \"rails s\" }\nneeds:\n  API_URL: { kind: http }\n"})
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"app": nil, "db": nil}}
	o := Orchestrator{Driver: f, Router: newOrch().Router}
	inst, _, err := o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inst.Compose["legacy--app"], []int{80}) {
		t.Fatalf("compose %v: the output's port is published", inst.Compose)
	}
	if e := envMap(t, shopDir); e["API_URL"] != fmt.Sprintf("http://127.0.0.1:%d", inst.Ports["legacy--app"]) {
		t.Fatalf("API_URL %q, ports %v", e["API_URL"], inst.Ports)
	}
	// Both the scenario and the repo bringing compose files is refused.
	repo(t, legacy, map[string]string{"holt.yml": "compose_files: [compose.yml]\n", "compose.yml": "services:\n  app: { image: php }\n"})
	if _, _, err := o.Up(context.Background(), shopDir); err == nil || !strings.Contains(err.Error(), "both bring compose files") {
		t.Fatalf("compose files from both: %v", err)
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
