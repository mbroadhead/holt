package orchestrator

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

// manualFiles is market with files start: manual, a dataset loaded into
// files, and web's FILES need optional when optional is set.
func manualFiles(t *testing.T, optional bool) (shopDir string, f *fakeDriver, rt *fakeRouter) {
	t.Helper()
	_, shopDir = market(t, "")
	dump := filepath.Join(t.TempDir(), "dump.sql")
	os.WriteFile(dump, []byte("rows\n"), 0o644)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("rows\n")))
	ws := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml")
	data, _ := os.ReadFile(ws)
	s := strings.Replace(string(data), "  files: { from: platform/files }\n", "  files: { from: platform/files, start: manual }\n", 1)
	s += fmt.Sprintf("datasets:\n  seed: { url: %s, sha256: %s, in: files, run: \"cat > %s\" }\n", dump, sum, filepath.Join(filepath.Dir(shopDir), "seeded.txt"))
	s += "bootstrap:\n  - { name: after-seed, after: seed, run: \"true\" }\n  - { name: in-files, in: files, run: \"true\" }\n" +
		"  - { name: count, in: web, run: \"echo x >> " + filepath.Join(filepath.Dir(shopDir), "ran.txt") + "\" }\n"
	os.WriteFile(ws, []byte(s), 0o644)
	if optional {
		repo(t, shopDir, map[string]string{"holt.yml": "processes: { web: \"rails s\" }\nneeds:\n  API_URL: { kind: http }\n  FILES: { kind: sftp, optional: true }\n"})
	}
	f = &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	return shopDir, f, &fakeRouter{routes: map[string]router.Route{}}
}

func members(inst *registry.Instance) []string { return slices.Sorted(maps.Keys(inst.Members)) }

// A start: manual component stays off on holt up, with its dataset, steps,
// ports and route; --only starts it beside what runs; a later plain up keeps
// it; holt down --only stops it alone; after holt down, holt up is back to
// the start: auto ones.
func TestManualComponentStartsOnlyWhenNamed(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	seeded := filepath.Join(filepath.Dir(shopDir), "seeded.txt")

	inst, _, err := o.Up(ctx, shopDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := members(inst); !slices.Equal(got, []string{"api", "web"}) || !slices.Equal(inst.Off, []string{"files"}) {
		t.Fatalf("members %v off %v", got, inst.Off)
	}
	if len(f.comps) != 0 || inst.Ports["files--sftp"] != 0 {
		t.Fatalf("files runs while off: comps %+v ports %v", f.comps, inst.Ports)
	}
	if _, err := os.Stat(seeded); err == nil {
		t.Fatal("the dataset of a component that is off loaded")
	}
	if _, ok := rt.routes["holt-market-files"]; ok {
		t.Fatal("a component that is off is routed")
	}

	if inst, _, err = o.UpWith(ctx, shopDir, UpOptions{Only: []string{"files"}}); err != nil {
		t.Fatal(err)
	}
	if got := members(inst); !slices.Equal(got, []string{"api", "files", "web"}) || len(inst.Off) != 0 {
		t.Fatalf("after --only files: members %v off %v", got, inst.Off)
	}
	if len(f.comps) != 1 || f.comps[0].Name != "files" {
		t.Fatalf("comps %+v", f.comps)
	}
	if got, _ := os.ReadFile(seeded); string(got) != "rows\n" {
		t.Fatalf("its dataset: %q", got)
	}
	if inst, _, err = o.Up(ctx, shopDir); err != nil || !slices.Contains(members(inst), "files") {
		t.Fatalf("a plain up stopped files: %v %v", members(inst), err)
	}

	// A stop: the driver only prunes what files and api still run, and no bootstrap step runs again.
	ranFile := filepath.Join(filepath.Dir(shopDir), "ran.txt")
	ran, _ := os.ReadFile(ranFile)
	if inst, err = o.DownOnly(ctx, Target{Dir: shopDir}, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(ranFile); !f.pruned || len(f.comps) != 1 || len(again) != len(ran) || len(ran) == 0 {
		t.Fatalf("down --only web: pruned %v comps %d, bootstrap ran %d times before and %d after", f.pruned, len(f.comps), len(ran)/2, len(again)/2)
	}
	if got := members(inst); !slices.Equal(got, []string{"api", "files"}) || !slices.Equal(inst.Off, []string{"web"}) {
		t.Fatalf("after down --only web: members %v off %v", got, inst.Off)
	}
	if _, ok := rt.routes["holt-market-web"]; ok {
		t.Fatal("web, now off, is still routed")
	}
	if inst, _, err = o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web"}}); err != nil || len(members(inst)) != 3 {
		t.Fatalf("web back: %v %v", members(inst), err)
	}

	if inst, err = o.DownOnly(ctx, Target{Dir: shopDir}, []string{"files"}); err != nil {
		t.Fatal(err)
	}
	if got := members(inst); inst.State != "up" || !slices.Equal(got, []string{"api", "web"}) || !slices.Equal(inst.Off, []string{"files"}) {
		t.Fatalf("after down --only files: %s members %v off %v", inst.State, got, inst.Off)
	}
	if _, ok := rt.routes["holt-market-files"]; ok || len(f.comps) != 0 {
		t.Fatalf("files still routed or run: routes %v comps %+v", slices.Collect(maps.Keys(rt.routes)), f.comps)
	}
	if _, err := o.DownOnly(ctx, Target{Dir: shopDir}, []string{"files"}); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("down --only of one that is off: %v", err)
	}

	o.UpWith(ctx, shopDir, UpOptions{Only: []string{"files"}})
	if _, err := o.Down(ctx, Target{Dir: shopDir}); err != nil {
		t.Fatal(err)
	}
	if inst, _, err = o.Up(ctx, shopDir); err != nil || slices.Contains(members(inst), "files") {
		t.Fatalf("up after down brought back files: %v %v", members(inst), err)
	}
	// --only alone: just that one, not the start: auto ones.
	o.Down(ctx, Target{Dir: shopDir})
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web"}}); err == nil || !strings.Contains(err.Error(), "holt up --only web,api") {
		t.Fatalf("--only web, which needs api: %v", err)
	}
	if inst, _, err = o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web", "api"}}); err != nil {
		t.Fatal(err)
	}
	if got := members(inst); !slices.Equal(got, []string{"api", "web"}) || !slices.Equal(inst.Off, []string{"files"}) {
		t.Fatalf("--only web,api: members %v off %v", got, inst.Off)
	}
	// From web's checkout, files alone: none of the checkout's own components runs.
	o.Down(ctx, Target{Dir: shopDir})
	if inst, _, err = o.UpWith(ctx, shopDir, UpOptions{Only: []string{"files"}}); err != nil {
		t.Fatal(err)
	}
	if got := members(inst); !slices.Equal(got, []string{"files"}) || !slices.Equal(inst.Off, []string{"api", "web"}) || inst.Member != "files" {
		t.Fatalf("--only files: members %v off %v member %q", got, inst.Off, inst.Member)
	}
	if _, err = o.DownOnly(ctx, Target{Instance: "market"}, []string{"files"}); err != nil {
		t.Fatal(err)
	}
	if inst, _ = Find(Target{Instance: "market"}); inst.State != "down" {
		t.Fatalf("down --only the last one left it %s", inst.State)
	}
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"nope"}}); err == nil || !strings.Contains(err.Error(), "has components api, files, web") {
		t.Fatalf("--only nope: %v", err)
	}
}

// holt config changes nothing of what is recorded as running, and a holt
// down --only that fails can be run again.
func TestConfigAndFailedPruneKeepTheRecord(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"files"}}); err != nil {
		t.Fatal(err)
	}
	var doc []byte
	inst, _, err := o.UpWith(ctx, shopDir, UpOptions{Config: &doc})
	if err != nil || len(members(inst)) != 3 {
		t.Fatalf("config shows %v: %v", members(inst), err)
	}
	rec, _ := Find(Target{Instance: "market"})
	if got := members(rec); !slices.Equal(got, []string{"files"}) || rec.State != "up" || !slices.Equal(rec.Off, []string{"api", "web"}) {
		t.Fatalf("after holt config: %s members %v off %v", rec.State, got, rec.Off)
	}
	if rec.Ports["web"] == 0 || rec.Ports["web"] != inst.Ports["web"] {
		t.Fatalf("the port config printed is not held: %v, printed %v", rec.Ports, inst.Ports)
	}

	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	f.fail = fmt.Errorf("docker is down")
	if _, err := o.DownOnly(ctx, Target{Dir: shopDir}, []string{"web"}); err == nil {
		t.Fatal("a failed prune passed")
	}
	f.fail = nil
	if inst, err = o.DownOnly(ctx, Target{Dir: shopDir}, []string{"web"}); err != nil || !slices.Equal(members(inst), []string{"api", "files"}) {
		t.Fatalf("again: members %v: %v", members(inst), err)
	}
	if _, ok := rt.routes["holt-market-web"]; ok {
		t.Fatal("web is still routed")
	}
}

// A need wired to a component that is off is refused, naming how to start
// both; the bootstrap steps of the component, and after its dataset, are left out.
func TestManualComponentWiredFromAutoOne(t *testing.T) {
	shopDir, f, rt := manualFiles(t, false)
	o := Orchestrator{Driver: f, Router: rt}
	if _, _, err := o.Up(context.Background(), shopDir); err == nil || !strings.Contains(err.Error(), "holt up --only web,files") {
		t.Fatalf("up with web needing files, off: %v", err)
	}
	plan, err := ResolveNamed(shopDir, "market")
	if err == nil {
		t.Fatalf("resolve: want the same refusal, got plan off %v", plan.Off)
	}
	shopDir, _, _ = manualFiles(t, true)
	if plan, err = Resolve(shopDir); err != nil {
		t.Fatal(err)
	}
	if len(plan.Workspace.Bootstrap) != 1 || plan.Workspace.Bootstrap[0].Name != "count" || len(plan.Workspace.Datasets) != 0 {
		t.Fatalf("steps %+v datasets %v of files, which is off", plan.Workspace.Bootstrap, plan.Workspace.Datasets)
	}
	// What spans every component, as rotating a dataset key, still sees its dataset.
	if _, ok := plan.Whole.Datasets["seed"]; !ok {
		t.Fatalf("whole scenario's datasets %v", plan.Whole.Datasets)
	}
}

// A secret a dataset decrypts with is never a container's, nor a process's.
func TestDatasetKeyIsHoltsAlone(t *testing.T) {
	_, shopDir := marketWithSecrets(t)
	ws := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml")
	data, _ := os.ReadFile(ws)
	keyFile := filepath.Join(t.TempDir(), "data_key")
	os.WriteFile(keyFile, []byte("k"), 0o600)
	s := strings.Replace(string(data), "secrets: { values: { MARKET_KEY:", "secrets: { values: { DATA_KEY: { from: \"file:"+keyFile+"\" }, MARKET_KEY:", 1)
	s += "datasets:\n  seed: { url: x.sql, sha256: " + strings.Repeat("0", 64) + ", key: DATA_KEY, run: \"true\" }\n"
	os.WriteFile(ws, []byte(s), 0o644)
	plan, err := Resolve(shopDir)
	if err != nil {
		t.Fatal(err)
	}
	for c, d := range plan.Deliver {
		if slices.Contains(d.Names, "DATA_KEY") {
			t.Fatalf("%s gets the dataset key", c)
		}
	}
	if !plan.DatasetKeys["DATA_KEY"] {
		t.Fatalf("dataset keys %v", plan.DatasetKeys)
	}
}
