package orchestrator

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
)

func headOf(t *testing.T, dir string) string {
	out, _ := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	return strings.TrimSpace(string(out))
}

func refMarket(t *testing.T) (platform, shopDir, ws string) {
	platform, shopDir = market(t, "")
	git(t, platform, "tag", "v1")
	os.WriteFile(filepath.Join(platform, "x"), []byte("2"), 0o644)
	git(t, platform, "add", ".")
	git(t, platform, "commit", "-qm", "two")
	git(t, platform, "tag", "v2")
	ws = filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml")
	data, _ := os.ReadFile(ws)
	os.WriteFile(ws, []byte(strings.Replace(string(data), "api: { from: platform/api }", "api: { from: platform/api, ref: v1 }", 1)), 0o644)
	return
}

func TestRefChangeMovesTheWorktree(t *testing.T) {
	platform, shopDir, ws := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	inst, _, err := o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(ws)
	os.WriteFile(ws, []byte(strings.Replace(string(data), "ref: v1", "ref: v2", 1)), 0o644)
	inst, _, err = o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	v2 := headOf(t, platform)
	got := headOf(t, inst.Members["api"].Checkout)

	if got != v2 {
		t.Errorf("ref changed to v2, api still runs %s", got[:8])
	}
}

// remoteRefMarket is refMarket with the workspace files in a remote source;
// edit rewrites market.yml there, commits and pulls it.
func remoteRefMarket(t *testing.T) (platform, shopDir string, edit func(old, new string)) {
	platform, shopDir, ws := refMarket(t)
	team := filepath.Join(t.TempDir(), "team")
	files := map[string]string{}
	for _, f := range []string{"market.yml", "repos.yml"} {
		data, _ := os.ReadFile(filepath.Join(filepath.Dir(ws), f))
		files[f] = string(data)
		os.Remove(filepath.Join(filepath.Dir(ws), f))
	}
	repo(t, team, files)
	os.WriteFile(filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "config.yml"), []byte("workspace_dirs:\n  - git: "+team+"\n"), 0o644)
	pull := func() {
		c, _ := config.Load()
		if _, _, err := c.Sources()[0].Pull(); err != nil {
			t.Fatal(err)
		}
	}
	pull()
	return platform, shopDir, func(old, new string) {
		data, _ := os.ReadFile(filepath.Join(team, "market.yml"))
		os.WriteFile(filepath.Join(team, "market.yml"), []byte(strings.ReplaceAll(string(data), old, new)), 0o644)
		git(t, team, "commit", "-qam", "edit")
		pull()
	}
}

// A remote source's changed ref is approved before up moves the worktree:
// refused, the worktree stays at the ref approved before.
func TestRefChangeRefusedLeavesTheWorktree(t *testing.T) {
	platform, shopDir, edit := remoteRefMarket(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}}
	inst, _, err := o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	v1 := headOf(t, inst.Members["api"].Checkout)
	edit("ref: v1", "ref: v2")
	Confirm = nil
	if _, _, err := o.Up(context.Background(), shopDir); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("up: %v", err)
	}
	if got := headOf(t, inst.Members["api"].Checkout); got != v1 || got == headOf(t, platform) {
		t.Errorf("refused up moved the worktree to %s", got[:8])
	}
}

// A changed ref the stale worktree's holt.yml cannot resolve (a component
// only the new ref has) is still approved before the worktree moves.
func TestRefChangeTheStaleWorktreeCannotResolveIsApprovedFirst(t *testing.T) {
	platform, shopDir, edit := remoteRefMarket(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}}
	inst, _, err := o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	v1 := headOf(t, inst.Members["api"].Checkout)
	data, _ := os.ReadFile(filepath.Join(platform, "holt.yml"))
	os.WriteFile(filepath.Join(platform, "holt.yml"), []byte(strings.Replace(string(data), "  api:\n", "  worker:\n    processes: { web: \"serve --port $PORT\" }\n    provides:\n      http: { process: web }\n  api:\n", 1)), 0o644)
	git(t, platform, "commit", "-qam", "worker")
	git(t, platform, "tag", "v3")
	edit("platform/api, ref: v1", "platform/worker, ref: v3")
	Confirm = nil
	if _, _, err := o.Up(context.Background(), shopDir); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("up: %v", err)
	}
	if got := headOf(t, inst.Members["api"].Checkout); got != v1 {
		t.Errorf("refused up moved the worktree to %s", got[:8])
	}
}

// Another instance's stale ref worktree asks for no grant only its old
// holt.yml had: the up it runs needs nothing new once it moves.
func TestStaleRefWorktreeAsksNothingAnotherUpNarrowed(t *testing.T) {
	platform, shopDir, edit := remoteRefMarket(t)
	src := filepath.Join(t.TempDir(), "token")
	os.WriteFile(src, []byte("tok"), 0o600)
	data, _ := os.ReadFile(filepath.Join(platform, "holt.yml"))
	os.WriteFile(filepath.Join(platform, "holt.yml"), []byte("secrets:\n  values:\n    T: { from: \"file:"+src+"\" }\n"+string(data)), 0o644)
	git(t, platform, "commit", "-qam", "secret")
	git(t, platform, "tag", "-f", "v1")
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}}
	if _, _, err := o.Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
	feat, _, err := o.UpWith(context.Background(), shopDir, UpOptions{Label: "feat"})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(platform, "holt.yml"), data, 0o644)
	git(t, platform, "commit", "-qam", "no secret")
	git(t, platform, "tag", "v3")
	edit("ref: v1", "ref: v3")
	if _, _, err := o.Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
	Confirm = nil
	if _, _, err := o.UpWith(context.Background(), shopDir, UpOptions{Label: "feat"}); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, feat.Members["api"].Checkout); got != headOf(t, platform) {
		t.Errorf("feat's api still runs %s", got[:8])
	}
}

func TestBindAwayFromARefKeepsTheUsersWorktree(t *testing.T) {
	platform, shopDir, _ := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	mine := platform + "-mine"
	git(t, platform, "worktree", "add", "-q", "-b", "mine", mine)
	os.WriteFile(filepath.Join(mine, "precious.txt"), []byte("uncommitted work"), 0o644)
	_, err := o.Bind(ctx, Target{Instance: "market"}, "api", mine)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mine, "precious.txt")); err != nil {
		t.Errorf("user's worktree %s deleted by destroy: %v", mine, err)
	}
}

// A bare repo's instances made before it was named by its own folder keep
// the old name, so their data is still found.
func TestDefaultProjectKeepsLegacy(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	src := filepath.Join(base, "src")
	os.MkdirAll(src, 0o755)
	git(t, src, "init", "-q", "-b", "main")
	git(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	bare := filepath.Join(base, "myapp", "repo.git")
	git(t, base, "clone", "-q", "--bare", src, bare)
	wt := filepath.Join(base, "myapp", "main")
	git(t, bare, "worktree", "add", "-q", wt, "main")
	id, err := gitwt.Identify(wt)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := defaultProject(id); p != "repo" {
		t.Fatalf("new instance: %q", p)
	}
	registry.Update(func(r *registry.Registry) error {
		r.Instances["myapp"] = &registry.Instance{Name: "myapp", Project: "myapp", Root: wt}
		return nil
	})
	if p, _ := defaultProject(id); p != "myapp" {
		t.Fatalf("existing instance under the old name: %q", p)
	}
	// Kept after its last instance goes, for its snapshots and approvals.
	registry.Update(func(r *registry.Registry) error {
		delete(r.Instances, "myapp")
		return nil
	})
	if p, _ := defaultProject(id); p != "myapp" {
		t.Fatalf("after the last instance: %q", p)
	}
}

// A ref only the remote has keeps its worktree when the remote is out of reach.
func TestRefCheckoutOffline(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	origin, repo := filepath.Join(base, "origin"), filepath.Join(base, "repo")
	os.MkdirAll(origin, 0o755)
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, base, "clone", "-q", origin, repo)
	git(t, origin, "branch", "release-2")
	path, err := RefCheckout("shop", "web", repo, "release-2", true)
	if err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(origin)
	if again, err := RefCheckout("shop", "web", repo, "release-2", true); err != nil || again != path {
		t.Fatalf("offline: %q %v", again, err)
	}
}

// holt up moves a ref worktree to origin's branch, not the repo's own, older one.
func TestRefCheckoutFollowsOrigin(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	origin, repo := filepath.Join(base, "origin"), filepath.Join(base, "repo")
	os.MkdirAll(origin, 0o755)
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, base, "clone", "-q", origin, repo)
	path, err := RefCheckout("shop", "web", repo, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "fix")
	if _, err := RefCheckout("shop", "web", repo, "main", true); err != nil {
		t.Fatal(err)
	}
	if got, want := headOf(t, path), headOf(t, origin); got != want {
		t.Errorf("ref worktree on %.8s, origin's main is %.8s", got, want)
	}
	// Origin's commit, held by no ref of the repo, is not work of the user's.
	git(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
	if why := unsaved(path); why != "" {
		t.Errorf("worktree at origin's commit: %s", why)
	}
}

// An image component bound to its own main checkout runs from it, not the image.
func TestBindImageMemberToItsMainCheckout(t *testing.T) {
	platform, shopDir := market(t, "")
	ws := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "market.yml")
	data, _ := os.ReadFile(ws)
	os.WriteFile(ws, []byte(strings.Replace(string(data), "api: { from: platform/api }", "api: { from: platform/api, image: org/api:1 }", 1)), 0o644)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	inst, err := o.Bind(ctx, Target{Instance: "market"}, "api", platform)
	if err != nil {
		t.Fatal(err)
	}
	if m := inst.Members["api"]; m.Image != "" || m.Checkout != platform {
		t.Fatalf("api after bind: %+v", m)
	}
}

// Binding a ref member elsewhere leaves no ref worktree behind.
func TestBindAwayFromARefMakesNoWorktree(t *testing.T) {
	platform, shopDir, _ := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	mine := platform + "-mine2"
	git(t, platform, "worktree", "add", "-q", "-b", "mine2", mine)
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "api", mine); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(refPath("market", "api")); err == nil {
		t.Fatal("ref worktree made again after bind moved api away")
	}
}

// The worktree holt keeps at a ref is not the user's to bind: up moves it
// back to the ref, and nothing would remove it.
func TestBindToTheRefWorktreeRefused(t *testing.T) {
	_, shopDir, _ := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	inst, _, err := o.Up(ctx, shopDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "api", inst.Members["api"].Checkout); err == nil || !strings.Contains(err.Error(), "scenario ref") {
		t.Fatalf("bind to holt's ref worktree: %v", err)
	}
}

// A local branch ahead of origin's is the developer's work: holt up keeps it.
func TestRefCheckoutKeepsLocalCommits(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	origin, repo := filepath.Join(base, "origin"), filepath.Join(base, "repo")
	os.MkdirAll(origin, 0o755)
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, base, "clone", "-q", origin, repo)
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "not pushed")
	path, err := RefCheckout("shop", "web", repo, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := headOf(t, path), headOf(t, repo); got != want {
		t.Errorf("ref worktree on %.8s, the repo's own main is %.8s", got, want)
	}
}

// Another fetch in the repo while holt fetches the ref, which rewrites
// FETCH_HEAD, does not move the ref worktree to that other ref.
func TestRefCheckoutIgnoresOtherFetches(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	origin, repo := filepath.Join(base, "origin"), filepath.Join(base, "repo")
	os.MkdirAll(origin, 0o755)
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, origin, "branch", "release")
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "two")
	git(t, base, "clone", "-q", origin, repo)
	git(t, repo, "reset", "-q", "--hard", "HEAD~1") // behind origin: holt fetches origin's
	// A git that, after each fetch, fetches release too, as another holt up or the user would.
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n\""+real+"\" \"$@\" || exit $?\ncase \"$*\" in *\" fetch \"*) [ -z \"$INNER\" ] && INNER=1 \""+real+"\" -C \""+repo+"\" fetch -q origin release ;; esac\nexit 0\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	path, err := RefCheckout("shop", "web", repo, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := headOf(t, path), headOf(t, origin); got != want {
		t.Errorf("ref worktree on %.8s, origin's main is %.8s", got, want)
	}
}

// Origin out of reach on a later holt up does not move a ref worktree back
// from origin's branch to the repo's own, older one.
func TestRefCheckoutOfflineKeepsOrigins(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	origin, repo := filepath.Join(base, "origin"), filepath.Join(base, "repo")
	os.MkdirAll(origin, 0o755)
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, base, "clone", "-q", origin, repo)
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "fix")
	path, err := RefCheckout("shop", "web", repo, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	want := headOf(t, origin)
	os.RemoveAll(origin)
	if _, err := RefCheckout("shop", "web", repo, "main", true); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, path); got != want {
		t.Errorf("offline: ref worktree moved to %.8s from origin's %.8s", got, want)
	}
}

// Offline, a ref worktree still follows the repo's own ref back, and to a
// different, older ref the scenario now names: only origin's commit for the
// same ref is kept.
func TestRefCheckoutOfflineFollowsLocalBack(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "c1")
	c1 := headOf(t, repo)
	git(t, repo, "tag", "v1.0")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "c2")
	path, err := RefCheckout("shop", "api", repo, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RefCheckout("shop", "api", repo, "v1.0", true); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, path); got != c1 {
		t.Errorf("ref changed to v1.0: worktree on %.8s, want %.8s", got, c1)
	}
	RefCheckout("shop", "api", repo, "main", true)
	git(t, repo, "reset", "-q", "--hard", "HEAD~1")
	if _, err := RefCheckout("shop", "api", repo, "main", true); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, path); got != c1 {
		t.Errorf("main reset back: worktree on %.8s, want %.8s", got, c1)
	}
}

// Binding away from a ref leaves holt's ref worktree, with work in it, where
// it is, even one git would not move (locked, or with submodules), and a later
// destroy and up of the instance neither removes nor reuses it.
func TestBindAwayFromARefKeepsWorkInIt(t *testing.T) {
	platform, shopDir, _ := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	ref := refPath("market", "api")
	os.WriteFile(filepath.Join(ref, "debug.txt"), []byte("uncommitted"), 0o644)
	git(t, platform, "worktree", "lock", ref)
	mine := platform + "-mine3"
	git(t, platform, "worktree", "add", "-q", "-b", "mine3", mine)
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "api", mine); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.Up(ctx, shopDir); err == nil || !strings.Contains(err.Error(), "will not use it") {
		t.Fatalf("up over a worktree with work holt bind left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ref, "debug.txt")); err != nil {
		t.Fatalf("uncommitted work lost: %v", err)
	}
	git(t, ref, "add", ".")
	git(t, ref, "commit", "-qm", "wip")
	if why := unsaved(ref); why == "" {
		t.Fatal("a commit on the detached HEAD counts as nothing unsaved")
	}
	// Once the user removes it, the path is holt's again.
	git(t, platform, "worktree", "remove", "-f", "-f", ref)
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
}

// A ref worktree whose repo moved (its .git link dangles) is no reason to
// refuse binding the member to the repo where it is now.
func TestBindAwayFromABrokenRefWorktree(t *testing.T) {
	platform, shopDir, _ := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	ref := refPath("market", "api")
	os.WriteFile(filepath.Join(ref, ".git"), []byte("gitdir: /nonexistent/.git/worktrees/api\n"), 0o644)
	mine := platform + "-mine4"
	git(t, platform, "worktree", "add", "-q", "-b", "mine4", mine)
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "api", mine); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Destroy(ctx, Target{Instance: "market"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ref, ".git")); err != nil {
		t.Fatalf("files of the broken worktree removed: %v", err)
	}
}

// A member holt bind pinned before Owned was cleared keeps Owned set on the
// user's own checkout; binding it again leaves no mark and no advice to
// remove that checkout, and the ref worktree stays holt's.
func TestBindAwayFromALegacyOwnedCheckout(t *testing.T) {
	platform, shopDir, _ := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	mine := platform + "-mine5"
	git(t, platform, "worktree", "add", "-q", "-b", "mine5", mine)
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "api", mine); err != nil {
		t.Fatal(err)
	}
	if err := registry.Update(func(r *registry.Registry) error {
		m := r.Instances["market"].Members["api"]
		m.Owned = true
		r.Instances["market"].Members["api"] = m
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(mine, "debug.txt"), []byte("uncommitted"), 0o644)
	other := platform + "-mine6"
	git(t, platform, "worktree", "add", "-q", "-b", "mine6", other)
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "api", other); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keptMark("market", "api")); err == nil {
		t.Fatal("the user's own checkout marked as holt's ref worktree kept by bind")
	}
	if _, err := os.Stat(filepath.Join(mine, "debug.txt")); err != nil {
		t.Fatalf("user's checkout touched: %v", err)
	}
}

// holt up does not move a ref worktree off commits made on its detached HEAD,
// which only its reflog would hold, and which a later bind or destroy deletes.
func TestRefCheckoutKeepsDetachedCommits(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	origin, repo := filepath.Join(base, "origin"), filepath.Join(base, "repo")
	os.MkdirAll(origin, 0o755)
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, base, "clone", "-q", origin, repo)
	path, err := RefCheckout("shop", "web", repo, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	git(t, path, "commit", "-q", "--allow-empty", "-m", "fix on the detached HEAD")
	mine := headOf(t, path)
	git(t, origin, "commit", "-q", "--allow-empty", "-m", "upstream")
	if _, err := RefCheckout("shop", "web", repo, "main", true); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, path); got != mine {
		t.Errorf("ref worktree moved to %.8s off the user's commit %.8s", got, mine)
	}
	if why := unsaved(path); why == "" {
		t.Error("the user's commit counts as nothing unsaved")
	}
}

// Binding away from a ref keeps holt's ref worktree when it holds ignored
// files, such as a .env.local, which git status does not list.
func TestBindAwayFromARefKeepsIgnoredFiles(t *testing.T) {
	platform, shopDir, _ := refMarket(t)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, shopDir); err != nil {
		t.Fatal(err)
	}
	ref := refPath("market", "api")
	exclude := filepath.Join(platform, ".git", "info", "exclude")
	data, _ := os.ReadFile(exclude)
	os.WriteFile(exclude, append(data, "\n.env.local\n"...), 0o644)
	os.WriteFile(filepath.Join(ref, ".env.local"), []byte("TOKEN=x"), 0o644)
	mine := platform + "-mine4"
	git(t, platform, "worktree", "add", "-q", "-b", "mine4", mine)
	if _, err := o.Bind(ctx, Target{Instance: "market"}, "api", mine); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ref, ".env.local")); err != nil {
		t.Fatalf("ignored file lost: %v", err)
	}
}

// Ignored directories in a ref worktree, holt's own .holt-<setup> and build
// output such as node_modules, are no work of the user's for bind to keep.
func TestUnsavedSkipsIgnoredDirectories(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(base, "repo")
	os.MkdirAll(repo, 0o755)
	git(t, repo, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("node_modules/\n.env.local\n"), 0o644)
	git(t, repo, "add", ".gitignore")
	git(t, repo, "commit", "-q", "-m", "init")
	path, err := RefCheckout("shop", "web", repo, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{".holt-ci", "node_modules/pkg"} {
		os.MkdirAll(filepath.Join(path, d), 0o755)
	}
	os.WriteFile(filepath.Join(path, ".holt-ci", ".gitignore"), []byte("*\n"), 0o644)
	os.WriteFile(filepath.Join(path, "node_modules", "pkg", "index.js"), nil, 0o644)
	if why := unsaved(path); why != "" {
		t.Fatalf("holt's .holt-ci and node_modules count as unsaved: %s", why)
	}
	os.WriteFile(filepath.Join(path, ".env.local"), []byte("TOKEN=x"), 0o644)
	if why := unsaved(path); why == "" {
		t.Error("an ignored .env.local counts as nothing unsaved")
	}
}

// An ignored file in an untracked directory, which plain --ignored reports as
// the directory alone, and a whole ignored data directory are the user's work.
func TestUnsavedKeepsIgnoredFilesInDirectories(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(base, "repo")
	os.MkdirAll(repo, 0o755)
	git(t, repo, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.sqlite3\npgdata/\ndist/\n"), 0o644)
	git(t, repo, "add", ".gitignore")
	git(t, repo, "commit", "-q", "-m", "init")
	path, err := RefCheckout("shop", "web", repo, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(path, "web", "dist"), 0o755)
	os.WriteFile(filepath.Join(path, "web", "dist", "app.js"), nil, 0o644)
	if why := unsaved(path); why != "" {
		t.Fatalf("build output in web/dist counts as unsaved: %s", why)
	}
	for _, f := range []string{"db/dev.sqlite3", "pgdata/base/1"} {
		p := filepath.Join(path, f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x"), 0o644)
		if why := unsaved(path); why == "" {
			t.Errorf("%s counts as nothing unsaved", f)
		}
		os.RemoveAll(filepath.Join(path, strings.Split(f, "/")[0]))
	}
}

// An untracked file counts as unsaved even where the repo hides untracked
// files from a plain git status.
func TestUnsavedSeesUntrackedWithShowUntrackedNo(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(base, "repo")
	os.MkdirAll(repo, 0o755)
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "config", "status.showUntrackedFiles", "no")
	os.WriteFile(filepath.Join(repo, "README"), nil, 0o644)
	git(t, repo, "add", "README")
	git(t, repo, "commit", "-q", "-m", "init")
	path, err := RefCheckout("shop", "web", repo, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if why := unsaved(path); why != "" {
		t.Fatalf("a clean ref worktree counts as unsaved: %s", why)
	}
	os.WriteFile(filepath.Join(path, "new.txt"), []byte("x"), 0o644)
	if why := unsaved(path); why == "" {
		t.Error("an untracked file counts as nothing unsaved under status.showUntrackedFiles=no")
	}
}

// A ref worktree with local changes stays where it is: checkout would refuse
// them, failing every up, or carry them onto origin's new commit.
func TestRefCheckoutKeepsLocalChanges(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	origin, repo := filepath.Join(base, "origin"), filepath.Join(base, "repo")
	os.MkdirAll(origin, 0o755)
	git(t, origin, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(origin, "app.txt"), []byte("1"), 0o644)
	git(t, origin, "add", ".")
	git(t, origin, "commit", "-q", "-m", "init")
	git(t, base, "clone", "-q", origin, repo)
	path, err := RefCheckout("shop", "web", repo, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	was := headOf(t, path)
	os.WriteFile(filepath.Join(path, "app.txt"), []byte("mine"), 0o644)
	os.WriteFile(filepath.Join(origin, "app.txt"), []byte("2"), 0o644)
	git(t, origin, "commit", "-q", "-am", "upstream")
	if _, err := RefCheckout("shop", "web", repo, "main", true); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, path); got != was {
		t.Errorf("ref worktree with local changes moved to %.8s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(path, "app.txt")); string(b) != "mine" {
		t.Errorf("local change lost: %q", b)
	}
}

// Two bare repos of one name, in different folders, would share a project,
// and with it snapshots, approvals and database prefixes: the second is refused.
func TestDefaultProjectRefusesAnotherRepoOfTheSameName(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	base, _ := filepath.EvalSymlinks(t.TempDir())
	src := filepath.Join(base, "src")
	os.MkdirAll(src, 0o755)
	git(t, src, "init", "-q", "-b", "main")
	git(t, src, "commit", "-q", "--allow-empty", "-m", "init")
	var ids []gitwt.Identity
	for _, dir := range []string{"work", "oss"} {
		bare := filepath.Join(base, dir, "api.git")
		git(t, base, "clone", "-q", "--bare", src, bare)
		wt := filepath.Join(base, dir, "main")
		git(t, bare, "worktree", "add", "-q", wt, "main")
		id, err := gitwt.Identify(wt)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if p, err := defaultProject(ids[0]); p != "api" || err != nil {
		t.Fatalf("first repo: %q %v", p, err)
	}
	registry.Update(func(r *registry.Registry) error {
		r.Instances["api"] = &registry.Instance{Name: "api", Project: "api", Root: ids[0].Root}
		return nil
	})
	if p, err := defaultProject(ids[0]); p != "api" || err != nil {
		t.Fatalf("first repo, with its instance: %q %v", p, err)
	}
	if _, err := defaultProject(ids[1]); err == nil || !strings.Contains(err.Error(), "set project:") {
		t.Fatalf("second repo of the same name: %v", err)
	}
}

// A ref whose holt.yml the new workspace file needs is checked from the stale
// worktree first: that one may not resolve, and up still moves it.
func TestRefChangeToAComponentOnlyTheNewRefHas(t *testing.T) {
	platform, shopDir, ws := refMarket(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}}
	inst, _, err := o.Up(context.Background(), shopDir)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(platform, "holt.yml"))
	os.WriteFile(filepath.Join(platform, "holt.yml"), []byte(strings.Replace(string(data), "  api:\n", "  worker:\n    processes: { web: \"serve --port $PORT\" }\n    provides:\n      http: { process: web }\n  api:\n", 1)), 0o644)
	git(t, platform, "commit", "-qam", "worker")
	git(t, platform, "tag", "v3")
	data, _ = os.ReadFile(ws)
	os.WriteFile(ws, []byte(strings.Replace(string(data), "platform/api, ref: v1", "platform/worker, ref: v3", 1)), 0o644)
	if _, _, err := o.Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, inst.Members["api"].Checkout); got != headOf(t, platform) {
		t.Errorf("api still runs %s", got[:8])
	}
}

// The plan read from a stale worktree never narrows the approval another
// instance of the workspace relies on.
func TestStaleRefWorktreeKeepsTheApproval(t *testing.T) {
	platform, shopDir, ws := refMarket(t)
	data, _ := os.ReadFile(ws)
	os.WriteFile(ws, []byte(strings.Replace(string(data), "files: { from: platform/files }", "files: { from: platform/files, ref: v1 }", 1)), 0o644)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"sftp": nil, "db": {5432}}}}
	if _, _, err := o.Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
	feat, _, err := o.UpWith(context.Background(), shopDir, UpOptions{Label: "feat"})
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "token")
	os.WriteFile(src, []byte("tok"), 0o600)
	data, _ = os.ReadFile(filepath.Join(platform, "holt.yml"))
	os.WriteFile(filepath.Join(platform, "holt.yml"), []byte("secrets:\n  values:\n    T: { from: \"file:"+src+"\" }\n"+string(data)), 0o644)
	git(t, platform, "commit", "-qam", "secret")
	git(t, platform, "tag", "v3")
	data, _ = os.ReadFile(ws)
	os.WriteFile(ws, []byte(strings.ReplaceAll(string(data), "ref: v1", "ref: v3")), 0o644)
	if _, _, err := o.Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
	Confirm = nil
	if _, _, err := o.UpWith(context.Background(), shopDir, UpOptions{Label: "feat"}); err != nil {
		t.Fatal(err)
	}
	if got := headOf(t, feat.Members["api"].Checkout); got != headOf(t, platform) {
		t.Errorf("feat's api still runs %s", got[:8])
	}
	if _, _, err := o.Up(context.Background(), shopDir); err != nil {
		t.Fatal(err)
	}
}
