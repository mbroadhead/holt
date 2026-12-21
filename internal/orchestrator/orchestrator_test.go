package orchestrator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

type fakeDriver struct {
	mu        sync.Mutex
	ups       map[string][]string
	owned     []string // what Instances reports
	destroyed []string
	clones    []string // from>to
	apps      []driver.App
	network   *driver.Network
	published map[string][]int  // what Published reports
	files     [][]string        // the last Up's compose file sets
	env       map[string]string // and what they interpolate
	comps     []driver.Component
	secrets   map[string]driver.Delivery
	pruned    bool  // the last Up only pruned
	fail      error // what Up returns
}

func (*fakeDriver) LogsCommand(inst *registry.Instance, services []string, follow bool) ([]string, error) {
	return append([]string{"logs", inst.Name, fmt.Sprint(follow)}, services...), nil
}
func (*fakeDriver) ExecCommand(inst *registry.Instance, service string, cmd []string, tty bool) ([]string, error) {
	return append([]string{"exec", inst.Name, service, fmt.Sprint(tty)}, cmd...), nil
}

func (f *fakeDriver) Published(context.Context, [][]string, []string, map[string]string) (map[string][]int, error) {
	return f.published, nil
}

func (f *fakeDriver) CloneDatabases(_ context.Context, from, to *registry.Instance) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clones = append(f.clones, from.Name+">"+to.Name)
	os.WriteFile(filepath.Join(to.Root, "cloned.txt"), []byte(from.Name), 0o644)
	return []string{"myapp_development"}, nil
}

func (*fakeDriver) Name() string { return "fake" }
func (f *fakeDriver) Up(_ context.Context, inst *registry.Instance, spec driver.Spec) error {
	svcs, apps := spec.Services, spec.Apps
	f.network, f.files, f.env, f.comps, f.secrets = spec.Network, spec.Files, spec.Env, spec.Components, spec.Secrets
	f.pruned = spec.Prune
	if f.fail != nil {
		return f.fail
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range svcs {
		f.ups[inst.Name] = append(f.ups[inst.Name], s.Name+":"+s.Version)
	}
	for _, a := range apps {
		f.ups[inst.Name] = append(f.ups[inst.Name], "app:"+a.Name)
		f.apps = append(f.apps, a)
	}
	return nil
}
func (f *fakeDriver) Down(context.Context, *registry.Instance) error { f.comps = nil; return nil }
func (f *fakeDriver) Destroy(_ context.Context, inst *registry.Instance) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.destroyed = append(f.destroyed, inst.Name)
	return nil
}
func (*fakeDriver) Status(context.Context, *registry.Instance) ([]driver.ServiceStatus, error) {
	return nil, nil
}
func (f *fakeDriver) Instances(context.Context) ([]string, error) { return f.owned, nil }

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// A main checkout and a worktree of one repo, both with postgres and redis.
func setup(t *testing.T) (main, wt string) {
	t.Helper()
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	t.Setenv("HOLT_CONFIG_DIR", t.TempDir())    // no workspaces unless a test writes one
	Confirm = func(string) bool { return true } // a person approves; grants_test checks refusal
	t.Cleanup(func() { Confirm = nil })
	base, _ := filepath.EvalSymlinks(t.TempDir())
	main = filepath.Join(base, "myapp")
	wt = filepath.Join(base, "myapp-feat")
	os.MkdirAll(main, 0o755)
	git(t, main, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: { version: \"15\" }\n  redis: {}\n"), 0o644)
	git(t, main, "add", ".")
	git(t, main, "commit", "-qm", "init")
	git(t, main, "worktree", "add", "-q", "-b", "Feat/X", wt)
	return main, wt
}

func TestTwoWorktreesGetSeparateInstances(t *testing.T) {
	main, wt := setup(t)
	f := &fakeDriver{ups: map[string][]string{}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()

	a, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	b, vars, err := o.Up(ctx, filepath.Join(wt, ".")) // from inside the worktree
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "myapp" || b.Name != "myapp-feat-x" {
		t.Fatalf("names %q %q", a.Name, b.Name)
	}
	seen := map[int]string{}
	for _, inst := range []*registry.Instance{a, b} {
		for k, p := range inst.Ports {
			if p == 0 || seen[p] != "" {
				t.Fatalf("port %d for %s/%s also used by %s", p, inst.Name, k, seen[p])
			}
			seen[p] = inst.Name + "/" + k
		}
	}
	if got := strings.Join(f.ups["myapp-feat-x"], ","); got != "postgres:15,redis:7" {
		t.Fatalf("driver got %s", got)
	}

	env, err := os.ReadFile(filepath.Join(wt, ".holt", "env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HOLT_INSTANCE=myapp-feat-x", "DATABASE_URL=postgres://postgres:postgres@127.0.0.1:", "/myapp_development", "REDIS_URL=redis://127.0.0.1:"} {
		if !strings.Contains(string(env), want) {
			t.Fatalf(".holt/env lacks %q:\n%s", want, env)
		}
	}
	if len(vars) == 0 {
		t.Fatal("no vars returned")
	}

	// Rerunning keeps every port.
	again, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	for k, p := range b.Ports {
		if again.Ports[k] != p {
			t.Fatalf("%s moved from %d to %d", k, p, again.Ports[k])
		}
	}

	if _, err := o.Destroy(ctx, Target{Dir: wt}); err != nil {
		t.Fatal(err)
	}
	if _, err := Find(Target{Dir: wt}); err != ErrNoInstance {
		t.Fatalf("after destroy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, ".holt")); !os.IsNotExist(err) {
		t.Fatal(".holt survived destroy")
	}
}

func TestParallelUpsNeverShareAPort(t *testing.T) {
	main, wt := setup(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, dir := range []string{main, wt} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = o.Up(context.Background(), dir)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	reg, _ := registry.Read()
	seen := map[int]bool{}
	for _, inst := range reg.Instances {
		for _, p := range inst.Ports {
			if seen[p] {
				t.Fatalf("port %d allocated twice", p)
			}
			seen[p] = true
		}
	}
	if len(seen) != 6 {
		t.Fatalf("want 6 ports, got %d", len(seen))
	}
}

func TestUnknownManifestKeyIsRejected(t *testing.T) {
	main, _ := setup(t)
	os.WriteFile(filepath.Join(main, "holt.local.yml"), []byte("servcies: {}\n"), 0o644)
	if _, err := Resolve(main); err == nil || !strings.Contains(err.Error(), "servcies") {
		t.Fatalf("want an error naming the typo, got %v", err)
	}
}

func TestUnknownVersionIsRejected(t *testing.T) {
	main, _ := setup(t)
	os.WriteFile(filepath.Join(main, "holt.local.yml"), []byte("services:\n  postgres: { version: \"9\" }\n"), 0o644)
	if _, err := Resolve(main); err == nil || !strings.Contains(err.Error(), "postgres version") {
		t.Fatalf("got %v", err)
	}
}

func TestDestroyByNameAfterTheWorktreeIsDeleted(t *testing.T) {
	_, wt := setup(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	if _, _, err := o.Up(context.Background(), wt); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(wt)
	if _, err := o.Destroy(context.Background(), Target{Instance: "myapp-feat-x"}); err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.Read()
	if len(reg.Instances) != 0 {
		t.Fatalf("left %v", reg.Instances)
	}
	if _, err := Find(Target{Instance: "nope"}); err == nil || !strings.Contains(err.Error(), "holt ls") {
		t.Fatalf("got %v", err)
	}
}

func TestAddingAServiceNeverReusesTheInstancesOwnPorts(t *testing.T) {
	main, _ := setup(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: {}\n"), 0o644)
	if _, _, err := o.Up(context.Background(), main); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: {}\n  redis: {}\n"), 0o644)
	inst, _, err := o.Up(context.Background(), main)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]string{}
	for k, p := range inst.Ports {
		if seen[p] != "" {
			t.Fatalf("%s and %s share port %d", k, seen[p], p)
		}
		seen[p] = k
	}
}
