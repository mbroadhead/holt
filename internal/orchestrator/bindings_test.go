package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

func newOrch() Orchestrator {
	return Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}, Router: &fakeRouter{routes: map[string]router.Route{}}}
}

func worktree(t *testing.T, repo, branch string) string {
	t.Helper()
	wt := repo + "-" + branch
	git(t, repo, "worktree", "add", "-q", "-b", branch, wt)
	return wt
}

func instance(t *testing.T, name string) *registry.Instance {
	t.Helper()
	reg, err := registry.Read()
	if err != nil {
		t.Fatal(err)
	}
	inst := reg.Instances[name]
	if inst == nil {
		t.Fatalf("no instance %s", name)
	}
	return inst
}

func envOfDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	_, vars, err := Env(Target{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, v := range vars {
		m[v.Key] = v.Value
	}
	return m
}

// The evaluation's failing sequence: a branch's instance made from one
// member's worktree, then a worktree of another member on the same branch.
func TestSecondMemberJoinsItsBranchInstance(t *testing.T) {
	web, api := shop(t)
	o, ctx := newOrch(), context.Background()
	if _, _, err := o.Up(ctx, web); err != nil {
		t.Fatal(err)
	}
	apiWt := worktree(t, api, "feat")
	inst, _, err := o.Up(ctx, apiWt)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Name != "shop-feat" || inst.Members["web"].Checkout != web || inst.Members["api"].Checkout != apiWt {
		t.Fatalf("first: %+v", inst.Members)
	}
	webWt := worktree(t, web, "feat")
	if inst, _, err = o.Up(ctx, webWt); err != nil {
		t.Fatalf("second member: %v", err)
	}
	if inst.Members["web"].Checkout != webWt || inst.Members["api"].Checkout != apiWt || inst.Root != apiWt {
		t.Fatalf("second: root %s, members %+v", inst.Root, inst.Members)
	}
	// One project, whichever member it is seen from.
	if inst.Project != "shop" {
		t.Fatalf("project %q", inst.Project)
	}
	fromWeb, fromAPI := envOfDir(t, webWt), envOfDir(t, apiWt)
	if fromWeb["DATABASE_URL"] != fromAPI["DATABASE_URL"] || !strings.HasSuffix(fromWeb["DATABASE_URL"], "/shop_development") {
		t.Fatalf("DATABASE_URL %q vs %q", fromWeb["DATABASE_URL"], fromAPI["DATABASE_URL"])
	}
	if fromWeb["HOLT_MEMBER"] != "web" || fromAPI["HOLT_MEMBER"] != "api" {
		t.Fatalf("members %q %q", fromWeb["HOLT_MEMBER"], fromAPI["HOLT_MEMBER"])
	}
	// The web worktree's .holt/env is its branch instance's; the main checkout's is untouched.
	if e := envMap(t, webWt); e["HOLT_INSTANCE"] != "shop-feat" || e["HOLT_MEMBER"] != "web" {
		t.Fatalf("web worktree env %v", e)
	}
	if e := envMap(t, web); e["HOLT_INSTANCE"] != "shop" {
		t.Fatalf("web main env %v", e)
	}
	// Running up again from the first member keeps both bindings.
	if inst, _, err = o.Up(ctx, apiWt); err != nil || inst.Members["web"].Checkout != webWt {
		t.Fatalf("again: %+v %v", inst, err)
	}

	// Removing one member's worktree keeps the instance for the other.
	kept, err := o.WorktreeRm(ctx, web, wtOf(t, web, webWt), true)
	if err != nil || len(kept) != 1 || kept[0] != "shop-feat" {
		t.Fatalf("rm: %v %v", kept, err)
	}
	if inst := instance(t, "shop-feat"); inst.Members["web"].Checkout != web || inst.Root != apiWt {
		t.Fatalf("after rm: root %s, members %+v", inst.Root, inst.Members)
	}
	if _, err := os.Stat(webWt); !os.IsNotExist(err) {
		t.Fatalf("worktree still there: %v", err)
	}
	// Removing the last one destroys it.
	if kept, err := o.WorktreeRm(ctx, api, wtOf(t, api, apiWt), true); err != nil || len(kept) != 0 {
		t.Fatalf("rm last: %v %v", kept, err)
	}
	reg, _ := registry.Read()
	if reg.Instances["shop-feat"] != nil || reg.Instances["shop"] == nil {
		t.Fatalf("instances %v", reg.Instances)
	}
}

func wtOf(t *testing.T, repo, path string) gitwt.Worktree {
	t.Helper()
	w, err := WorktreeFind(repo, path)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestEachMembersHooksRunInItsOwnCheckout(t *testing.T) {
	web, api := shop(t)
	for _, dir := range []string{web, api} {
		os.WriteFile(filepath.Join(dir, "holt.yml"), []byte("hooks:\n  after_create: [echo created >> created.log]\n  after_up: [echo up >> up.log]\n"), 0o644)
		git(t, dir, "add", ".")
		git(t, dir, "commit", "-qm", "hooks")
	}
	o, ctx := newOrch(), context.Background()
	for range 2 {
		if _, _, err := o.Up(ctx, web); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{web, api} {
		created, _ := os.ReadFile(filepath.Join(dir, "created.log"))
		up, _ := os.ReadFile(filepath.Join(dir, "up.log"))
		if string(created) != "created\n" || string(up) != "up\nup\n" {
			t.Fatalf("%s: created %q, up %q", filepath.Base(dir), created, up)
		}
	}
	if inst := instance(t, "shop"); !inst.Done["after_create:web@"+web] || !inst.Done["after_create:api@"+api] {
		t.Fatalf("done %v", inst.Done)
	}
	// A member that moves to a worktree on the branch is set up there.
	if _, _, err := o.Up(ctx, worktree(t, api, "feat")); err != nil {
		t.Fatal(err)
	}
	webWt := worktree(t, web, "feat")
	if _, _, err := o.Up(ctx, webWt); err != nil {
		t.Fatal(err)
	}
	if created, _ := os.ReadFile(filepath.Join(webWt, "created.log")); string(created) != "created\n" {
		t.Fatalf("web worktree not set up: %q", created)
	}
}

func TestALabelMakesASecondInstanceOfOneBranch(t *testing.T) {
	web, _ := shop(t)
	o, ctx := newOrch(), context.Background()
	if _, _, err := o.Up(ctx, web); err != nil {
		t.Fatal(err)
	}
	demo, _, err := o.UpWith(ctx, web, UpOptions{Label: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if demo.Name != "shop-demo" || demo.Main || demo.Hosts["web"] != "web.demo.shop.localhost" || demo.Members["web"].Checkout != web {
		t.Fatalf("demo %+v", demo)
	}
	main := instance(t, "shop")
	if demo.Ports["web"] == main.Ports["web"] || demo.Ports["postgres"] == main.Ports["postgres"] {
		t.Fatal("demo shares ports with the main instance")
	}
	// The main checkout keeps showing the main instance until focused elsewhere.
	if envgen.Focused(web) != "shop" {
		t.Fatalf("focused %q", envgen.Focused(web))
	}
	if inst, err := Find(Target{Dir: web}); err != nil || inst.Name != "shop" {
		t.Fatalf("find: %v %v", inst, err)
	}
	if err := Focus(web, "shop-demo"); err != nil {
		t.Fatal(err)
	}
	if inst, err := Find(Target{Dir: web}); err != nil || inst.Name != "shop-demo" {
		t.Fatalf("find focused: %v %v", inst, err)
	}
	if e := envMap(t, web); e["HOLT_INSTANCE"] != "shop-demo" {
		t.Fatalf(".holt/env %v", e)
	}
	// Up again by name, from anywhere.
	if again, _, err := o.UpWith(ctx, t.TempDir(), UpOptions{Instance: "shop-demo"}); err != nil || again.Name != "shop-demo" {
		t.Fatalf("up --instance: %v %v", again, err)
	}
	// Destroying it moves focus back.
	if _, err := o.Destroy(ctx, Target{Instance: "shop-demo"}); err != nil {
		t.Fatal(err)
	}
	if envgen.Focused(web) != "shop" {
		t.Fatalf("focus after destroy %q", envgen.Focused(web))
	}
}

func TestBindPinsAMember(t *testing.T) {
	web, _ := shop(t)
	o, ctx := newOrch(), context.Background()
	if _, _, err := o.Up(ctx, web); err != nil {
		t.Fatal(err)
	}
	other := worktree(t, web, "other")
	inst, err := o.Bind(ctx, Target{Dir: web}, "web", other)
	if err != nil {
		t.Fatal(err)
	}
	if m := inst.Members["web"]; m.Checkout != other || !m.Pinned || inst.Root != other {
		t.Fatalf("bound %+v root %s", m, inst.Root)
	}
	if e := envMap(t, other); e["HOLT_INSTANCE"] != "shop" {
		t.Fatalf("env %v", e)
	}
	// holt up from the main checkout does not take it back.
	if _, _, err := o.Up(ctx, web); err == nil || !strings.Contains(err.Error(), "holt bind web=") {
		t.Fatalf("up from main: %v", err)
	}
	if _, err := o.Bind(ctx, Target{Instance: "shop"}, "web", t.TempDir()); err == nil {
		t.Fatal("bound to a directory that is no checkout")
	}
}

func TestHoltYmlEnv(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	t.Setenv("HOLT_CONFIG_DIR", t.TempDir())
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	repo(t, dir, map[string]string{"holt.yml": "project: notes\nenv:\n  PERL5LIB: local/lib/perl5\n  SELF: \"http://{{ .Host }}\"\n"})
	o, ctx := newOrch(), context.Background()
	if _, _, err := o.Up(ctx, dir); err != nil {
		t.Fatal(err)
	}
	e := envMap(t, dir)
	if e["PERL5LIB"] != "local/lib/perl5" || e["SELF"] != "http://notes.localhost" {
		t.Fatalf("env %v", e)
	}
	if e2 := envOfDir(t, dir); e2["PERL5LIB"] != "local/lib/perl5" {
		t.Fatalf("holt env %v", e2)
	}
}

// holt edit and holt run point a member at another repo in the workspace
// file: a binding recorded for the old repo no longer holds the member.
func TestBoundCheckoutFollowsAMemberToAnotherRepo(t *testing.T) {
	old, now, wt := t.TempDir(), t.TempDir(), t.TempDir()
	repo(t, old, map[string]string{"a": "a"})
	repo(t, now, map[string]string{"a": "a"})
	cur := &registry.Instance{Members: map[string]registry.Member{"api": {Checkout: old}}}
	if got, _, conflict := boundCheckout(cur, "api", now, now, true); got != now || conflict {
		t.Fatalf("bound to %s (conflict %v), want the member's new repo %s", got, conflict, now)
	}
	// Another checkout of the same repo is still a binding that stays.
	git(t, now, "worktree", "add", "-q", "-b", "feat", filepath.Join(wt, "feat"))
	cur.Members["api"] = registry.Member{Checkout: filepath.Join(wt, "feat")}
	if got, _, _ := boundCheckout(cur, "api", now, now, false); got != filepath.Join(wt, "feat") {
		t.Fatalf("bound to %s, want the recorded worktree of the same repo", got)
	}
}
