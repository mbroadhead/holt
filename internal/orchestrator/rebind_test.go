package orchestrator

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mbroadhead/holt/internal/registry"
)

// holt bind of one member leaves the worktree, and the work in it, of another.
func TestBindLeavesOtherRefWorktrees(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	editMarket(t, "api: { from: platform/api", "api: { from: platform/api, ref: HEAD")
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(refPath("market", "api"), "WORK.txt")
	if err := os.WriteFile(work, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(filepath.Dir(shopDir), "shop-spike")
	if out, err := exec.Command("git", "-C", shopDir, "worktree", "add", "-b", "spike", wt).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "web", wt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(work); err != nil {
		t.Fatalf("binding web deleted api's uncommitted work: %v", err)
	}
}

// The branch's own instance goes with the worktree two of its components run from.
func TestWorktreeRmOfTwoComponents(t *testing.T) {
	platform, _ := market(t, "")
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f, Router: newOrch().Router}
	ctx := context.Background()
	wt := filepath.Join(filepath.Dir(platform), "platform-feat")
	if out, err := exec.Command("git", "-C", platform, "worktree", "add", "-b", "feat", wt).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	inst, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	w, err := WorktreeFind(platform, "feat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.WorktreeRm(ctx, platform, w, true); err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.Read()
	if i := reg.Instances[inst.Name]; i != nil {
		_, _, uerr := o.UpWith(ctx, "", UpOptions{Instance: i.Name})
		t.Fatalf("left: root %s members %+v; up again: %v", i.Root, i.Members, uerr)
	}
}

// An instance anchored to the worktree that goes moves to the main checkout.
func TestWorktreeRmOfTheRoot(t *testing.T) {
	_, shopDir := market(t, "")
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f, Router: newOrch().Router}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(filepath.Dir(shopDir), "shop-spike")
	if out, err := exec.Command("git", "-C", shopDir, "worktree", "add", "-b", "spike", wt).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "web", wt); err != nil {
		t.Fatal(err)
	}
	w, _ := WorktreeFind(shopDir, "spike")
	if _, err := o.WorktreeRm(ctx, shopDir, w, true); err != nil {
		t.Fatal(err)
	}
	if _, _, uerr := o.UpWith(ctx, "", UpOptions{Instance: "market"}); uerr != nil {
		t.Fatalf("up again: %v", uerr)
	}
}

// A component keeps its image when its repo's main checkout becomes the root.
func TestImageOutlivesARootChange(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	editMarket(t, "files: { from: platform/files", "files: { from: platform/files, image: org/files:1")
	platform := filepath.Join(filepath.Dir(shopDir), "platform")
	os.WriteFile(filepath.Join(platform, "files", "compose.yml"), []byte("services:\n  sftp: { build: . }\n  db: { image: postgres }\n"), 0o644)
	inst, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web", "api", "files"}})
	if err != nil {
		t.Fatal(err)
	}
	if inst, err = o.DownOnly(ctx, Target{Instance: "market"}, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	if inst, err = o.DownOnly(ctx, Target{Instance: "market"}, []string{"api"}); err != nil {
		t.Fatal(err)
	}
	if inst.Members["files"].Image == "" {
		t.Errorf("after down --only api: files lost its image, comps %+v", f.comps)
	}
	inst, _, err = o.UpWith(ctx, "", UpOptions{Instance: "market"})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Members["files"].Image == "" {
		t.Errorf("after up: files lost its image, comps %+v", f.comps)
	}
}

// Holt's own worktree at a ref keeps no branch's instance alive.
func TestWorktreeRmBesideARef(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	editMarket(t, "api: { from: platform/api", "api: { from: platform/api, ref: HEAD")
	wt := filepath.Join(filepath.Dir(shopDir), "shop-feat")
	if out, err := exec.Command("git", "-C", shopDir, "worktree", "add", "-b", "feat", wt).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	inst, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := WorktreeFind(shopDir, "feat")
	if kept, err := o.WorktreeRm(ctx, shopDir, w, true); err != nil || len(kept) != 0 {
		t.Fatalf("kept %v: %v", kept, err)
	}
	if reg, _ := registry.Read(); reg.Instances[inst.Name] != nil {
		t.Fatalf("%s is left", inst.Name)
	}
}

// An instance rooted under a symlinked state dir is not stale.
func TestSymlinkedStateDirIsNotStale(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(os.Getenv("HOLT_STATE_DIR"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOLT_STATE_DIR", link)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	editMarket(t, "api: { from: platform/api", "api: { from: platform/api, ref: HEAD")
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	if _, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.Read()
	if stale := Stale(reg); len(stale) != 0 {
		t.Fatalf("stale: %s", staleReason(stale[0]))
	}
}

// wt rm keeps an instance whose other member runs from the user's own worktree,
// though an older holt bind left Owned set on it.
func TestWorktreeRmBesideALegacyOwnedCheckout(t *testing.T) {
	platform, shopDir, _ := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	wt, mine := shopDir+"-feat", platform+"-mine"
	git(t, shopDir, "worktree", "add", "-q", "-b", "feat", wt)
	git(t, platform, "worktree", "add", "-q", "-b", "mine", mine)
	inst, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Bind(ctx, Target{Instance: inst.Name}, "api", mine); err != nil {
		t.Fatal(err)
	}
	registry.Update(func(r *registry.Registry) error {
		m := r.Instances[inst.Name].Members["api"]
		m.Owned = true
		r.Instances[inst.Name].Members["api"] = m
		return nil
	})
	w, err := WorktreeFind(shopDir, "feat")
	if err != nil {
		t.Fatal(err)
	}
	kept, err := o.WorktreeRm(ctx, shopDir, w, true)
	if reg, _ := registry.Read(); err != nil || len(kept) != 1 || reg.Instances[inst.Name] == nil {
		t.Fatalf("kept %v: %v", kept, err)
	}
}

// Removing the ref worktree an instance is rooted at leaves its component at
// the ref, in a new one, and components that are off, off.
func TestWorktreeRmOfARefWorktree(t *testing.T) {
	platform, shopDir, _ := refMarket(t)
	state, err := filepath.EvalSymlinks(os.Getenv("HOLT_STATE_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOLT_STATE_DIR", state)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	if _, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	w, err := WorktreeFind(platform, refPath("market", "api"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.WorktreeRm(ctx, platform, w, true); err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.Read()
	inst := reg.Instances["market"]
	if m := inst.Members["api"]; !atRef(inst, "api") || m.Ref != "v1" {
		t.Fatalf("api left its ref: %+v", m)
	}
	if _, err := os.Stat(refPath("market", "api")); err != nil {
		t.Fatal(err)
	}
	if _, on := inst.Members["web"]; on {
		t.Fatal("web, off, came up")
	}
}

// A component since deleted from the scenario does not stop holt down --only.
func TestDownOnlyBesideADeletedComponent(t *testing.T) {
	shopDir, f, rt := manualFiles(t, true)
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	withExtra(t, shopDir, "{ from: \"file:/etc/hosts\" }")
	if _, _, err := o.UpWith(ctx, shopDir, UpOptions{Only: []string{"web", "api", "extra"}}); err != nil {
		t.Fatal(err)
	}
	editMarket(t, "  extra: { from: extra, start: manual }\n", "")
	inst, err := o.DownOnly(ctx, Target{Instance: "market"}, []string{"web"})
	if err != nil {
		t.Fatal(err)
	}
	if len(inst.Members) != 1 || inst.Members["api"].Checkout == "" {
		t.Fatalf("members %v, want api alone", inst.Members)
	}
}

// wt rm does not start an instance that is down.
func TestWorktreeRmLeavesADownInstanceDown(t *testing.T) {
	_, shopDir := market(t, "")
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	wt := shopDir + "-spike"
	git(t, shopDir, "worktree", "add", "-q", "-b", "spike", wt)
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "web", wt); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Down(ctx, Target{Instance: "market"}); err != nil {
		t.Fatal(err)
	}
	w, err := WorktreeFind(shopDir, "spike")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.WorktreeRm(ctx, shopDir, w, true); err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.Read()
	if inst := reg.Instances["market"]; inst.State != "down" || inst.Members["web"].Checkout == wt {
		t.Fatalf("state %s, web %+v", inst.State, inst.Members["web"])
	}
}
