package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/secrets"
)

// editMarket replaces a in market.yml by b.
func editMarket(t *testing.T, a, b string) {
	t.Helper()
	p := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml")
	data, _ := os.ReadFile(p)
	if !strings.Contains(string(data), a) {
		t.Fatalf("market.yml has no %q", a)
	}
	os.WriteFile(p, []byte(strings.Replace(string(data), a, b, 1)), 0o644)
}

// withExtra adds a start: manual component of its own repo, with secret FK.
func withExtra(t *testing.T, shopDir, secret string) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(shopDir), "extra")
	repo(t, dir, map[string]string{"holt.yml": "processes: { web: x }\nsecrets: { values: { FK: " + secret + " } }\n"})
	p := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "repos.yml")
	data, _ := os.ReadFile(p)
	os.WriteFile(p, append(data, "extra: { path: "+dir+" }\n"...), 0o644)
	editMarket(t, "  web: { from: shop }\n", "  web: { from: shop }\n  extra: { from: extra, start: manual }\n")
}

// What runs under holt up --capture stays captured when a component stops.
func TestDownOnlyKeepsCapture(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web", "api", "files"}, Capture: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.DownOnly(ctx, Target{Dir: shopDir}, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	if !f.pruned || f.network == nil || f.network.Capture == nil {
		t.Fatalf("pruned %v without capture: %+v", f.pruned, f.network)
	}
	if _, _, err := o.Up(ctx, shopDir); err != nil || f.network != nil {
		t.Fatalf("a plain up still captures: %+v %v", f.network, err)
	}
}

// One approval covers a scenario's components on and off: holt approve asks
// for those off, and an instance without one takes nothing from another's.
func TestApprovalSpansComponentsOff(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	withExtra(t, shopDir, "{ from: \"file:/etc/hosts\" }")
	only := UpOptions{Only: []string{"extra"}}
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	yes := Confirm
	Confirm = nil
	if _, _, err := o.UpWith(ctx, shopDir, only); err == nil {
		t.Fatal("an unapproved secret passed")
	}
	Confirm = yes
	if p, err := Approve(shopDir, ""); err != nil || !slices.ContainsFunc(p, func(g string) bool { return strings.HasPrefix(g, "secret FK ") }) {
		t.Fatalf("holt approve asked for %v: %v", p, err)
	}
	Confirm = nil
	if _, _, err := o.UpWith(ctx, shopDir, only); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Label: "two"}); err != nil {
		t.Fatal(err)
	}
	if _, err := SecretEnv(ctx, Target{Instance: "market"}, "start web"); err != nil {
		t.Fatalf("another instance's up took the approval: %v", err)
	}
	if _, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"extra"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.UpWith(ctx, shopDir, only); err != nil {
		t.Fatalf("on again: %v", err)
	}
	// A grant the config itself drops while extra is off asks again once it is back.
	if _, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"extra"}); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(filepath.Dir(shopDir), "extra", "holt.yml")
	was, _ := os.ReadFile(extra)
	os.WriteFile(extra, []byte("processes: { web: x }\n"), 0o644)
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(extra, was, 0o644)
	if _, _, err := o.UpWith(ctx, shopDir, only); err == nil {
		t.Fatal("a grant removed and added back was not asked for again")
	}
}

// A component that cannot be read blocks neither holt approve nor the
// others' revoking, and keeps no grant the config dropped approved.
func TestUnreadableComponentOff(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	t.Setenv("HOME", t.TempDir())
	if _, _, _, err := secrets.Keygen(config.Dir()); err != nil {
		t.Fatal(err)
	}
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	log := filepath.Join(filepath.Dir(shopDir), "mint.log")
	withExtra(t, shopDir, "{ from: \"file:/etc/hosts\" }")
	web := filepath.Join(shopDir, "holt.yml")
	without, _ := os.ReadFile(web)
	with := string(without) + "secrets: { values: { TOKEN: { mint: \"echo minted >> " + log + "; echo tok\", revoke: \"echo revoked >> " + log + "\" } } }\n"
	os.WriteFile(web, []byte(with), 0o644)
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web", "api", "extra"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := SecretEnv(ctx, Target{Instance: "market"}, "start"); err != nil {
		t.Fatal(err)
	}
	if _, err := o.DownOnly(ctx, Target{Dir: shopDir}, []string{"extra"}); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(filepath.Dir(shopDir), "extra"))

	os.Remove(approvalPath("market"))
	if p, err := Approve(shopDir, ""); err != nil || len(p) == 0 {
		t.Fatalf("approve with extra gone: %v %v", p, err)
	}
	os.WriteFile(web, without, 0o644)
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(web, []byte(with), 0o644)
	yes := Confirm
	Confirm = nil
	if _, _, err := o.Up(ctx, shopDir); err == nil {
		t.Fatal("a grant removed and added back was not asked for again")
	}
	Confirm = yes
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(log); !strings.HasSuffix(string(got), "revoked\n") {
		t.Fatalf("web's secret was not revoked: %q", got)
	}
}

// Destroy revokes what a component turned off since minted.
func TestDestroyRevokesForComponentsOff(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	t.Setenv("HOME", t.TempDir())
	if _, _, _, err := secrets.Keygen(config.Dir()); err != nil {
		t.Fatal(err)
	}
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	log := filepath.Join(filepath.Dir(shopDir), "mint.log")
	withExtra(t, shopDir, "{ mint: \"echo minted >> "+log+"; echo tok\", revoke: \"echo revoked >> "+log+"\" }")
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web", "api", "extra"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := SecretEnv(ctx, Target{Instance: "market"}, "start"); err != nil {
		t.Fatal(err)
	}
	registry.Update(func(r *registry.Registry) error { r.Instances["market"].Ran = nil; return nil }) // as an older holt recorded it
	if _, err := o.DownOnly(ctx, Target{Dir: shopDir}, []string{"extra"}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(log); string(got) != "minted\nrevoked\n" {
		t.Fatalf("log %q", got)
	}
}

// An intercept to a component's own compose: container goes with the component.
func TestInterceptToAComponentOff(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	editMarket(t, "  web: { from: shop }\n", "  web: { from: shop }\n  mock: { from: shop, start: manual, compose: { build: ., port: 80 } }\n")
	editMarket(t, "wire:\n", "network: { default: { egress: deny }, intercept: { api.example.com: mock:80 } }\nwire:\n")
	if _, _, err := (Orchestrator{Driver: f, Router: rt}).Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
}

// Holt's worktree at a ref stays holt's while its component goes off and on,
// also when the instance is anchored to it, and goes with the instance.
func TestRefWorktreeOutlivesOnlyItsInstance(t *testing.T) {
	for _, on := range []string{"api: { from: platform/api", "files: { from: platform/files"} {
		shopDir, f, rt := manualFiles(t, true)
		o := Orchestrator{Driver: f, Router: rt}
		ctx := context.Background()
		editMarket(t, on, on+", ref: HEAD")
		if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web", "api", "files"}}); err != nil {
			t.Fatal(err)
		}
		name, _, _ := strings.Cut(on, ":")
		wt := refPath("market", name)
		for range 2 {
			if _, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"web"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web"}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"web"}); err != nil {
			t.Fatal(err)
		}
		reg, _ := registry.Read()
		if m := reg.Instances["market"].Members[name]; !m.Owned || m.Ref != "HEAD" {
			t.Fatalf("%s lost its ref: %+v", name, m)
		}
		if _, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"files"}); err != nil {
			t.Fatal(err)
		}
		if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(wt); err == nil {
			t.Fatalf("destroy left %s", wt)
		}
	}
}

// What a component that is off came to need since, unapproved, neither stops
// destroy nor the revoking for the ones on.
func TestDestroyWithAnUnapprovedComponentOff(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	t.Setenv("HOME", t.TempDir())
	if _, _, _, err := secrets.Keygen(config.Dir()); err != nil {
		t.Fatal(err)
	}
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	log := filepath.Join(filepath.Dir(shopDir), "mint.log")
	withExtra(t, shopDir, "{ from: \"file:/etc/hosts\" }")
	web := filepath.Join(shopDir, "holt.yml")
	data, _ := os.ReadFile(web)
	os.WriteFile(web, append(data, "secrets: { values: { TOKEN: { mint: \"echo minted >> "+log+"; echo tok\", revoke: \"echo revoked >> "+log+"\" } } }\n"...), 0o644)
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web", "api", "extra"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := SecretEnv(ctx, Target{Instance: "market"}, "start"); err != nil {
		t.Fatal(err)
	}
	if _, err := o.DownOnly(ctx, Target{Dir: shopDir}, []string{"extra"}); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(filepath.Dir(shopDir), "never.log")
	os.WriteFile(filepath.Join(filepath.Dir(shopDir), "extra", "holt.yml"),
		[]byte("processes: { web: x }\nsecrets: { values: { FK: { mint: \"echo x\", revoke: \"touch "+bad+"\" } } }\n"), 0o644)
	Confirm = nil
	if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(log); string(got) != "minted\nrevoked\n" {
		t.Fatalf("log %q", got)
	}
	if _, err := os.Stat(bad); err == nil {
		t.Fatal("an unapproved revoke command ran")
	}
}

// Destroy asks to approve nothing when there is nothing to revoke.
func TestDestroyAsksNothingWithoutMint(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	web := filepath.Join(shopDir, "holt.yml")
	data, _ := os.ReadFile(web)
	if err := os.WriteFile(web, append(data, "secrets: { values: { FK: { from: \"file:/etc/hosts\" } } }\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := Confirm
	t.Cleanup(func() { Confirm = orig })
	Confirm = func(q string) bool { t.Errorf("destroy asked: %s", q); return false }
	if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
		t.Fatal(err)
	}
}

// A shared server stays in use while the component on it is off, and destroy
// drops that component's databases.
func TestSharedServerOfAComponentOff(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		shopDir, f, rt := manualFiles(t, true)
		withExtra(t, shopDir, "{ from: \"file:/etc/hosts\" }")
		os.WriteFile(filepath.Join(filepath.Dir(shopDir), "extra", "holt.yml"), []byte("processes: { web: x }\nservices: { postgres: { isolation: shared } }\n"), 0o644)
		d := &sqlDriver{snapDriver: &snapDriver{fakeDriver: f}, dbs: map[string]map[string]bool{}}
		o := Orchestrator{Driver: d, Router: rt}
		ctx := context.Background()
		all := UpOptions{Only: []string{"web", "api", "extra"}}
		inst, _, err := o.UpWith(ctx, shopDir, all)
		if err != nil {
			t.Fatal(err)
		}
		srv := inst.Shared["postgres"]
		d.dbs[srv] = map[string]bool{"market_development": false}
		if claimed { // as an older holt recorded it
			registry.Update(func(r *registry.Registry) error {
				r.Instances["market"].Claimed, r.Instances["market"].Checked = true, nil
				return nil
			})
		}
		if _, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"extra"}); err != nil {
			t.Fatal(err)
		}
		items, err := o.Prune(ctx, false)
		if err != nil || slices.ContainsFunc(items, func(i PruneItem) bool { return i.Kind == "server" }) {
			t.Fatalf("prune would remove %v: %v", items, err)
		}
		if reg, _ := registry.Read(); !serverInUse(reg, srv) {
			t.Fatal("the server counts as unused")
		}
		if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
			t.Fatal(err)
		}
		if len(d.dbs[srv]) != 0 {
			t.Fatalf("databases left: %v", d.dbs[srv])
		}
		if _, _, err := o.UpWith(ctx, shopDir, all); err != nil {
			t.Fatalf("up anew: %v", err)
		}
	}
}
