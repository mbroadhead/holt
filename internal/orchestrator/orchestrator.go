// Package orchestrator sequences every command. It is the only place that
// decides order; each step checks current state first, so rerunning a failed
// or interrupted command finishes it.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/hooks"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/ports"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

var ErrNoInstance = errors.New("no holt instance for this checkout: run holt up first")

type Orchestrator struct {
	Driver driver.Driver
	Router router.Router // nil: no routes
}

// Plan is what a checkout asks for, before anything runs.
type Plan struct {
	ID       gitwt.Identity
	Project  string
	Instance string
	Preset   catalog.Preset // zero when none applies
	Services []catalog.Resolved
	Hooks    map[string][]string
}

func Resolve(dir string) (Plan, error) {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return Plan{}, err
	}
	m, err := manifest.Load(id.Root)
	if err != nil {
		return Plan{}, err
	}
	project := gitwt.Slug(m.Project)
	if project == "" {
		project = id.DefaultProject()
	}
	// Merge order, last wins: preset, then holt.yml and holt.local.yml.
	name := m.Preset
	if name == "" {
		if name, err = catalog.Detect(id.Root); err != nil {
			return Plan{}, err
		}
	}
	var preset catalog.Preset
	if name != "" && name != "none" {
		if preset, err = catalog.GetPreset(name); err != nil {
			return Plan{}, err
		}
	}
	want := map[string]string{}
	for _, svc := range preset.Services {
		want[svc] = ""
	}
	for svc, opts := range m.Services {
		want[svc] = opts.Version
	}
	svcs, err := catalog.Resolve(want)
	if err != nil {
		return Plan{}, err
	}
	hookSet := map[string][]string{}
	for _, src := range []map[string][]string{preset.Hooks, m.Hooks} {
		for k, v := range src {
			if !slices.Contains(catalog.HookNames, k) {
				return Plan{}, fmt.Errorf("unknown hook %q (have: %v)", k, catalog.HookNames)
			}
			hookSet[k] = v
		}
	}
	return Plan{ID: id, Project: project, Instance: id.Instance(project), Preset: preset, Services: svcs, Hooks: hookSet}, nil
}

// Up adopts the checkout if new, allocates or re-verifies ports, starts and
// waits for services, then writes .holt/env.
func (o Orchestrator) Up(ctx context.Context, dir string) (*registry.Instance, []envgen.Var, error) {
	plan, err := Resolve(dir)
	if err != nil {
		return nil, nil, err
	}
	// Ports of services already running are ours; only stopped ones are probed.
	running := map[string]bool{}
	if reg, err := registry.Read(); err == nil {
		if inst := reg.Instances[plan.Instance]; inst != nil && inst.Root == plan.ID.Root {
			sts, err := o.Driver.Status(ctx, inst)
			if err != nil {
				return nil, nil, err
			}
			for _, s := range sts {
				running[s.Service] = s.State == "running"
			}
		}
	}

	var inst registry.Instance
	err = registry.Update(func(r *registry.Registry) error {
		cur := r.Instances[plan.Instance]
		if cur == nil {
			cur = &registry.Instance{Name: plan.Instance, State: "adopted", Created: time.Now()}
			r.Instances[plan.Instance] = cur
		} else if cur.Root != plan.ID.Root {
			return fmt.Errorf("instance %s already belongs to %s; set a different project: in holt.local.yml", plan.Instance, cur.Root)
		}
		cur.Project, cur.Root, cur.Main, cur.Branch = plan.Project, plan.ID.Root, plan.ID.Main, plan.ID.Branch
		cur.Preset = plan.Preset.Name
		cur.Services = map[string]string{}
		old := cur.Ports
		cur.Ports = map[string]int{}
		taken := r.TakenPorts()
		// shortcut: the web port is never re-probed, since the app may be the one
		// holding it; re-probe once holt exec records the app's pid.
		keys := []string{"web"}
		for _, s := range plan.Services {
			cur.Services[s.Name] = s.Version
			keys = append(keys, s.Name)
		}
		for _, k := range keys {
			p := old[k]
			if p == 0 || (k != "web" && !running[k] && !ports.Free(p)) {
				if p, err = ports.Next(taken); err != nil {
					return err
				}
				taken[p] = true
			}
			cur.Ports[k] = p
		}
		cur.Updated = time.Now()
		inst = *cur
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	vars, err := envgen.Build(&inst, plan.Services, plan.Preset)
	if err != nil {
		return nil, nil, err
	}
	if err := hooks.Run("before_up", inst.Root, plan.Hooks["before_up"], vars); err != nil {
		return nil, nil, err
	}
	if len(plan.Services) > 0 {
		if err := o.Driver.Up(ctx, &inst, plan.Services); err != nil {
			return nil, nil, err
		}
	}
	if err := envgen.Write(inst.Root, vars); err != nil {
		return nil, nil, err
	}
	if err := setState(inst.Name, "up"); err != nil {
		return nil, nil, err
	}
	inst.State = "up"
	if o.Router != nil {
		// Services are up either way; a missing route is a warning with its fix.
		if err := o.Router.Ensure(ctx); err != nil {
			warn("no route for %s: %v", inst.Name, err)
		} else if err := o.Router.Upsert(ctx, router.WebRoute(&inst)); err != nil {
			warn("no route for %s: %v", inst.Name, err)
		}
	}
	// after_create runs until it succeeds once, so a failed setup is retried by the next up.
	if !inst.SetUp {
		if err := hooks.Run("after_create", inst.Root, plan.Hooks["after_create"], vars); err != nil {
			return nil, nil, err
		}
		if err := registry.Update(func(r *registry.Registry) error {
			if cur := r.Instances[inst.Name]; cur != nil {
				cur.SetUp = true
			}
			return nil
		}); err != nil {
			return nil, nil, err
		}
		inst.SetUp = true
	}
	return &inst, vars, hooks.Run("after_up", inst.Root, plan.Hooks["after_up"], vars)
}

// Down stops services and keeps their data.
func (o Orchestrator) Down(ctx context.Context, t Target) (*registry.Instance, error) {
	inst, err := Find(t)
	if err != nil {
		return nil, err
	}
	if err := runHook(inst, "before_down"); err != nil {
		return nil, err
	}
	if err := o.Driver.Down(ctx, inst); err != nil {
		return nil, err
	}
	o.unroute(ctx, inst)
	return inst, setState(inst.Name, "down")
}

// Destroy stops services, deletes their data, and forgets the instance.
func (o Orchestrator) Destroy(ctx context.Context, t Target) (*registry.Instance, error) {
	inst, err := Find(t)
	if err != nil {
		return nil, err
	}
	if err := runHook(inst, "before_destroy"); err != nil {
		return nil, err
	}
	if err := o.Driver.Destroy(ctx, inst); err != nil {
		return nil, err
	}
	o.unroute(ctx, inst)
	if err := os.RemoveAll(registry.InstanceDir(inst.Name)); err != nil {
		return nil, err
	}
	os.RemoveAll(filepath.Join(inst.Root, ".holt"))
	return inst, registry.Update(func(r *registry.Registry) error {
		delete(r.Instances, inst.Name)
		return nil
	})
}

func (o Orchestrator) Status(ctx context.Context, t Target) (*registry.Instance, []driver.ServiceStatus, error) {
	inst, err := Find(t)
	if err != nil {
		return nil, nil, err
	}
	sts, err := o.Driver.Status(ctx, inst)
	return inst, sts, err
}

// Env renders the env of the instance as recorded, not as holt.yml now says.
func Env(t Target) (*registry.Instance, []envgen.Var, error) {
	inst, err := Find(t)
	if err != nil {
		return nil, nil, err
	}
	vars, err := envOf(inst)
	return inst, vars, err
}

func envOf(inst *registry.Instance) ([]envgen.Var, error) {
	svcs, err := catalog.Resolve(inst.Services)
	if err != nil {
		return nil, err
	}
	var preset catalog.Preset
	if inst.Preset != "" {
		if preset, err = catalog.GetPreset(inst.Preset); err != nil {
			return nil, err
		}
	}
	return envgen.Build(inst, svcs, preset)
}

// Process is the command of a preset process, such as web.
func Process(dir, name string) (string, error) {
	plan, err := Resolve(dir)
	if err != nil {
		return "", err
	}
	p, ok := plan.Preset.Processes[name]
	if !ok {
		return "", fmt.Errorf("no process %q in preset %q", name, plan.Preset.Name)
	}
	return p.Cmd, nil
}

// runHook runs a stop-side hook. A checkout that is gone, or whose holt.yml no
// longer parses, can still be stopped, so a failed resolve skips the hook.
func runHook(inst *registry.Instance, name string) error {
	plan, err := Resolve(inst.Root)
	if err != nil || len(plan.Hooks[name]) == 0 {
		return nil
	}
	vars, err := envOf(inst)
	if err != nil {
		return err
	}
	return hooks.Run(name, inst.Root, plan.Hooks[name], vars)
}

// Target names an instance: by name when Instance is set, else the one whose
// checkout contains Dir.
type Target struct {
	Dir      string
	Instance string
}

func Find(t Target) (*registry.Instance, error) {
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	if t.Instance != "" {
		if inst := reg.Instances[t.Instance]; inst != nil {
			return inst, nil
		}
		return nil, fmt.Errorf("no instance %q: holt ls lists them", t.Instance)
	}
	id, err := gitwt.Identify(t.Dir)
	if err != nil {
		return nil, err
	}
	for _, inst := range reg.Instances {
		if inst.Root == id.Root {
			return inst, nil
		}
	}
	return nil, ErrNoInstance
}

// unroute drops the instance's route; a stopped router has none to drop.
func (o Orchestrator) unroute(ctx context.Context, inst *registry.Instance) {
	if o.Router == nil {
		return
	}
	if err := o.Router.Remove(ctx, router.WebRoute(inst).ID); err != nil && !errors.Is(err, router.ErrDown) {
		warn("route for %s not removed: %v", inst.Name, err)
	}
}

func warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "holt: warning: "+format+"\n", args...)
}

func setState(name, state string) error {
	return registry.Update(func(r *registry.Registry) error {
		if inst := r.Instances[name]; inst != nil {
			inst.State, inst.Updated = state, time.Now()
		}
		return nil
	})
}
