package orchestrator

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

type meterDriver struct {
	*fakeDriver
	disk []driver.Usage
}

func (m meterDriver) Memory(context.Context) ([]driver.Usage, int64, error) { return m.disk, 8e9, nil }
func (m meterDriver) Disk(context.Context, []*registry.Instance) ([]driver.Usage, int64, error) {
	return m.disk, 10e9, nil
}

// age sets when an instance was last used.
func age(t *testing.T, name string, d time.Duration) {
	t.Helper()
	if err := registry.Update(func(r *registry.Registry) error {
		r.Instances[name].Updated = time.Now().Add(-d)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGCStopsIdleAndDestroysLongStoppedWorktrees(t *testing.T) {
	main, wt := setup(t)
	f := &fakeDriver{ups: map[string][]string{}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	m, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	w, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	age(t, m.Name, 13*time.Hour)

	items, _ := o.GC(ctx, Scope{}, 12*time.Hour, 0, false)
	if len(items) != 1 || items[0] != (GCItem{"stop", m.Name, items[0].IdleSecs}) {
		t.Fatalf("dry run: %+v", items)
	}
	if reg, _ := registry.Read(); reg.Instances[m.Name].State != "up" {
		t.Fatal("dry run stopped it")
	}

	// A live process started with holt exec keeps an idle instance up.
	sleep := exec.Command("sleep", "30")
	sleep.Start()
	defer sleep.Process.Kill()
	Attach(m.Name, "web", sleep.Process.Pid, "sleep 30")
	age(t, m.Name, 13*time.Hour)
	if items, _ := o.GC(ctx, Scope{}, 12*time.Hour, 0, true); len(items) != 0 {
		t.Fatalf("stopped an instance in use: %+v", items)
	}
	sleep.Process.Kill()
	sleep.Wait()

	if items, err := o.GC(ctx, Scope{}, 12*time.Hour, 0, true); err != nil || len(items) != 1 {
		t.Fatalf("%+v %v", items, err)
	}
	if reg, _ := registry.Read(); reg.Instances[m.Name].State != "down" {
		t.Fatal("not stopped")
	}

	// Down for 15 days: the worktree's instance goes, the main checkout's stays.
	if _, err := o.Down(ctx, Target{Instance: w.Name}); err != nil {
		t.Fatal(err)
	}
	age(t, m.Name, 15*24*time.Hour)
	age(t, w.Name, 15*24*time.Hour)
	items, err = o.GC(ctx, Scope{}, 12*time.Hour, 14*24*time.Hour, true)
	if err != nil || len(items) != 1 || items[0].Action != "destroy" || items[0].Instance != w.Name {
		t.Fatalf("%+v %v", items, err)
	}
	reg, _ := registry.Read()
	if reg.Instances[w.Name] != nil || reg.Instances[m.Name] == nil {
		t.Fatal("wrong instance destroyed")
	}

	// Scope narrows it.
	age(t, m.Name, 13*time.Hour)
	setState(m.Name, "up")
	age(t, m.Name, 13*time.Hour)
	if items, _ := o.GC(ctx, Scope{Workspace: "other"}, 12*time.Hour, 0, false); len(items) != 0 {
		t.Fatalf("out of scope: %+v", items)
	}
}

// A kept worktree instance survives gc --destroy-after, and prune once its
// checkout is gone.
func TestKeepSparesGCAndPrune(t *testing.T) {
	_, wt := setup(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	w, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Keep(Target{Instance: w.Name}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Down(ctx, Target{Instance: w.Name}); err != nil {
		t.Fatal(err)
	}
	age(t, w.Name, 15*24*time.Hour)
	if items, err := o.GC(ctx, Scope{}, 12*time.Hour, 14*24*time.Hour, true); err != nil || len(items) != 0 {
		t.Fatalf("gc of a kept instance: %+v %v", items, err)
	}
	if _, _, err := o.Up(ctx, wt); err != nil { // up again keeps the mark
		t.Fatal(err)
	}
	os.RemoveAll(wt)
	items, err := o.Prune(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Kind == "instance" {
			t.Fatalf("prune took a kept instance: %+v", it)
		}
	}
	if reg, _ := registry.Read(); reg.Instances[w.Name] == nil || !reg.Instances[w.Name].Keep {
		t.Fatal("kept instance is gone, or lost its mark")
	}
	if _, err := Keep(Target{Instance: w.Name}, false); err != nil {
		t.Fatal(err)
	}
	if items, _ := o.Prune(ctx, false); len(items) == 0 {
		t.Fatal("prune leaves an instance no longer kept")
	}
}

func TestDuGroupsAndSortsLargestFirst(t *testing.T) {
	main, wt := setup(t)
	f := &fakeDriver{ups: map[string][]string{}}
	ctx := context.Background()
	m, _, _ := Orchestrator{Driver: f}.Up(ctx, main)
	w, _, _ := Orchestrator{Driver: f}.Up(ctx, wt)
	o := Orchestrator{Driver: meterDriver{f, []driver.Usage{
		{Instance: m.Name, Service: "postgres", Kind: "volume", Bytes: 100},
		{Instance: m.Name, Service: "postgres", Kind: "container", Bytes: 5},
		{Instance: m.Name, Service: "redis", Kind: "volume", Bytes: 50},
		{Instance: w.Name, Service: "postgres", Kind: "volume", Bytes: 500},
		{Instance: "gone", Service: "postgres", Kind: "volume", Bytes: 7},
		{Service: "holt-proxy:1", Kind: "image", Bytes: 3},
	}}}
	rep, err := o.Du(ctx, Scope{}, true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rep.Rows {
		got = append(got, r.Workspace+"/"+r.Instance+"/"+r.Service)
	}
	want := []string{
		"myapp/" + w.Name + "/postgres", "myapp/" + m.Name + "/postgres", "myapp/" + m.Name + "/redis",
		"(orphan)/gone/postgres", "(shared)/images/holt-proxy:1",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v\nwant %v", got, want)
		}
	}
	if rep.Rows[1].Bytes != 105 || rep.Total != 665 || rep.Other != 10e9-665 || rep.Rows[0].State != "up" {
		t.Fatalf("%+v", rep)
	}
	rep, _ = o.Du(ctx, Scope{Instance: m.Name}, false)
	if len(rep.Rows) != 2 || rep.Total != 155 || rep.Other != 0 {
		t.Fatalf("scoped: %+v", rep)
	}
}

func TestTreeUsageSumsDescendants(t *testing.T) {
	ps := map[int]proc{
		10: {1, 100, 1}, 11: {10, 20, 2}, 12: {11, 3, 0}, 13: {1, 1000, 50},
	}
	if rss, cpu := treeUsage(ps, 10); rss != 123 || cpu != 3 {
		t.Fatal(rss, cpu)
	}
	if rss, _ := treeUsage(ps, 99); rss != 0 {
		t.Fatal(rss)
	}
	if _, err := processes(context.Background()); err != nil || os.Getpid() == 0 {
		t.Fatal(err)
	}
}

// Overview groups instances by workspace or project, and lists a workspace
// file that has no instance.
func TestOverviewGroupsInstancesAndListsIdleWorkspaces(t *testing.T) {
	main, wt := setup(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	for _, dir := range []string{main, wt} {
		if _, _, err := o.Up(ctx, dir); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "shop.yml"), []byte("name: shop\nmembers:\n  api: { path: "+t.TempDir()+" }\n"), 0o644)

	ov, err := o.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Groups) != 2 {
		t.Fatalf("groups: %+v", ov.Groups)
	}
	app, shop := ov.Groups[0], ov.Groups[1]
	if app.Name != "myapp" || app.Kind != "project" || len(app.Instances) != 2 {
		t.Errorf("project group: %+v", app)
	}
	if shop.Name != "shop" || shop.Kind != "workspace" || len(shop.Instances) != 0 || len(shop.Members) != 1 {
		t.Errorf("workspace group: %+v", shop)
	}
}

// An up instance with no running container and nothing on its port is idle;
// one whose port answers, or whose holt start process lives, is not. A
// project instance whose checkout a workspace instance runs names it.
func TestOverviewFlagsIdleAndSupersededInstances(t *testing.T) {
	listening := map[int]bool{20012: true}
	orig := answers
	answers = func(p int) bool { return listening[p] }
	t.Cleanup(func() { answers = orig })
	orphan := &registry.Instance{Name: "plugin", Project: "plugin", Root: "/src/plugin", State: "up", Ports: map[string]int{"web": 20003}}
	ws := &registry.Instance{Name: "shop", Workspace: "shop", State: "up", Ports: map[string]int{"storefront": 20012, "proxy": 20012},
		Members: map[string]registry.Member{"storefront": {Checkout: "/src/plugin"}}}
	starting := &registry.Instance{Name: "api", Project: "api", Root: "/src/api", State: "up", Ports: map[string]int{"web": 20000},
		Started: []registry.Proc{{Pid: os.Getpid(), Command: "web"}}}
	down := &registry.Instance{Name: "old", Project: "old", Root: "/src/old", State: "down", Ports: map[string]int{"web": 20020}}
	exited := &registry.Instance{Name: "billing", Project: "billing", Root: "/src/billing", State: "up", Ports: map[string]int{"web": 20004}}
	reg := &registry.Registry{Instances: map[string]*registry.Instance{"plugin": orphan, "shop": ws, "api": starting, "old": down, "billing": exited}}

	check := func(inst *registry.Instance, sts []driver.ServiceStatus, idle bool, host string) OverviewInstance {
		t.Helper()
		oi := OverviewInstance{Instance: inst, Services: sts}
		oi.annotate()
		if oi.Idle != idle || oi.Hosts[HostKeys(inst)[0]] != host {
			t.Errorf("%s: idle %v hosts %v, want idle %v and %q", inst.Name, oi.Idle, oi.Hosts, idle, host)
		}
		return oi
	}
	check(orphan, nil, true, HostStopped)
	check(ws, []driver.ServiceStatus{{Service: "proxy", State: "running"}}, false, HostListening)
	check(starting, nil, false, HostRunning)
	check(down, nil, false, "")
	// A container that ran and exited keeps nothing up.
	check(exited, []driver.ServiceStatus{{Service: "init", State: "exited"}}, true, HostStopped)
	// Up containers with a stopped host process: not idle, but its port is reported stopped.
	check(exited, []driver.ServiceStatus{{Service: "db", State: "running"}}, false, HostStopped)

	check(exited, []driver.ServiceStatus{{Service: "db", State: "restarting"}}, false, HostStopped)
	shared := *exited
	shared.Shared = map[string]string{"postgres": "billing-postgres-17"}
	check(&shared, nil, false, HostStopped)

	if got := runsIn(reg, "/src/plugin"); len(got) != 1 || got[0] != "shop" {
		t.Errorf("runsIn: %v", got)
	}
	ws.State = "down"
	if got := runsIn(reg, "/src/plugin"); len(got) != 0 {
		t.Errorf("runsIn counts one that is down: %v", got)
	}
	if got := runsIn(reg, "/src/api"); len(got) != 0 {
		t.Errorf("runsIn api: %v", got)
	}
}
