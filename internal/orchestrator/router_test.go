package orchestrator

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/router"
)

type fakeRouter struct{ routes map[string]router.Route }

func (*fakeRouter) Ensure(context.Context) error { return nil }
func (f *fakeRouter) Upsert(_ context.Context, r router.Route) error {
	f.routes[r.ID] = r
	return nil
}
func (f *fakeRouter) Remove(_ context.Context, id string) error {
	delete(f.routes, id)
	return nil
}
func (*fakeRouter) Rebuild(context.Context, []router.Route) error { return nil }
func (f *fakeRouter) IDs(context.Context) ([]string, error) {
	return slices.Collect(maps.Keys(f.routes)), nil
}
func (*fakeRouter) URL(_ context.Context, host string) (string, error) {
	return "http://" + host, nil
}

func TestUpRoutesEachWorktreeByHost(t *testing.T) {
	main, wt := setup(t)
	rt := &fakeRouter{routes: map[string]router.Route{}}
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}, Router: rt}
	ctx := context.Background()
	a, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	ra, rb := rt.routes["holt-myapp-web"], rt.routes["holt-myapp-feat-x-web"]
	if ra.Host != "myapp.localhost" || rb.Host != "feat-x.myapp.localhost" {
		t.Fatalf("routes %+v", rt.routes)
	}
	if !strings.HasSuffix(rb.Upstream, ":"+strconv.Itoa(b.Ports["web"])) || !strings.HasSuffix(ra.Upstream, ":"+strconv.Itoa(a.Ports["web"])) {
		t.Fatalf("upstreams %+v", rt.routes)
	}
	env, _ := os.ReadFile(filepath.Join(wt, ".holt", "env"))
	if !strings.Contains(string(env), "HOLT_HOST=feat-x.myapp.localhost") {
		t.Fatalf("env:\n%s", env)
	}
	if _, err := o.Down(ctx, Target{Dir: wt}); err != nil {
		t.Fatal(err)
	}
	if _, ok := rt.routes["holt-myapp-feat-x-web"]; ok || len(rt.routes) != 1 {
		t.Fatalf("after down: %+v", rt.routes)
	}
}

func TestRoutingOffPointsAppsAtLocalhost(t *testing.T) {
	t.Setenv("HOLT_ROUTER", "off")
	_, wt := setup(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}} // the CLI drops the router when off
	inst, _, err := o.Up(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	env, _ := os.ReadFile(filepath.Join(wt, ".holt", "env"))
	if !strings.Contains(string(env), "HOLT_HOST=localhost\n") {
		t.Fatalf("env:\n%s", env)
	}
	want := "http://localhost:" + strconv.Itoa(inst.Ports["web"])
	if got := router.LocalURL(inst, router.Host(inst)); got != want {
		t.Fatalf("LocalURL = %q, want %q", got, want)
	}
	if got := router.LocalURL(inst, "nothing.localhost"); got != "" {
		t.Fatalf("LocalURL of an unrouted host = %q", got)
	}
}

func TestNamedSetupKeepsItsEnvApartAndRoutesNothing(t *testing.T) {
	_, wt := setup(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	if _, _, err := o.Up(context.Background(), wt); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOLT_SETUP", "ci")
	if !router.Off() {
		t.Fatal("a named setup routes by default")
	}
	inst, _, err := o.Up(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	ci, _ := os.ReadFile(filepath.Join(wt, ".holt-ci", "env"))
	if !strings.Contains(string(ci), "HOLT_HOST=localhost\n") || !strings.Contains(string(ci), "HOLT_INSTANCE="+inst.Name) {
		t.Fatalf(".holt-ci/env:\n%s", ci)
	}
	def, _ := os.ReadFile(filepath.Join(wt, ".holt", "env"))
	if !strings.Contains(string(def), "HOLT_HOST=feat-x.myapp.localhost") {
		t.Fatalf(".holt/env, the default setup's, changed:\n%s", def)
	}
	t.Setenv("HOLT_ROUTER", "on")
	if router.Off() {
		t.Fatal("HOLT_ROUTER=on does not route a named setup")
	}
}
