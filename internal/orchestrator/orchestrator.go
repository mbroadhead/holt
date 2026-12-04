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
	"time"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/ports"
	"github.com/mbroadhead/holt/internal/registry"
)

var ErrNoInstance = errors.New("no holt instance for this checkout: run holt up first")

type Orchestrator struct {
	Driver driver.Driver
}

// Plan is what a checkout asks for, before anything runs.
type Plan struct {
	ID       gitwt.Identity
	Project  string
	Instance string
	Services []catalog.Resolved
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
	want := map[string]string{}
	for name, opts := range m.Services {
		want[name] = opts.Version
	}
	svcs, err := catalog.Resolve(want)
	if err != nil {
		return Plan{}, err
	}
	return Plan{ID: id, Project: project, Instance: id.Instance(project), Services: svcs}, nil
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

	vars, err := envgen.Build(&inst, plan.Services)
	if err != nil {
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
	return &inst, vars, setState(inst.Name, "up")
}

// Down stops services and keeps their data.
func (o Orchestrator) Down(ctx context.Context, dir string) (*registry.Instance, error) {
	inst, err := Find(dir)
	if err != nil {
		return nil, err
	}
	if err := o.Driver.Down(ctx, inst); err != nil {
		return nil, err
	}
	return inst, setState(inst.Name, "down")
}

// Destroy stops services, deletes their data, and forgets the instance.
func (o Orchestrator) Destroy(ctx context.Context, dir string) (*registry.Instance, error) {
	inst, err := Find(dir)
	if err != nil {
		return nil, err
	}
	if err := o.Driver.Destroy(ctx, inst); err != nil {
		return nil, err
	}
	if err := os.RemoveAll(registry.InstanceDir(inst.Name)); err != nil {
		return nil, err
	}
	os.RemoveAll(filepath.Join(inst.Root, ".holt"))
	return inst, registry.Update(func(r *registry.Registry) error {
		delete(r.Instances, inst.Name)
		return nil
	})
}

func (o Orchestrator) Status(ctx context.Context, dir string) (*registry.Instance, []driver.ServiceStatus, error) {
	inst, err := Find(dir)
	if err != nil {
		return nil, nil, err
	}
	sts, err := o.Driver.Status(ctx, inst)
	return inst, sts, err
}

// Env renders the env of the instance as recorded, not as holt.yml now says.
func Env(dir string) (*registry.Instance, []envgen.Var, error) {
	inst, err := Find(dir)
	if err != nil {
		return nil, nil, err
	}
	svcs, err := catalog.Resolve(inst.Services)
	if err != nil {
		return nil, nil, err
	}
	vars, err := envgen.Build(inst, svcs)
	return inst, vars, err
}

// Find is the instance whose checkout contains dir.
func Find(dir string) (*registry.Instance, error) {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return nil, err
	}
	reg, err := registry.Read()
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

func setState(name, state string) error {
	return registry.Update(func(r *registry.Registry) error {
		if inst := r.Instances[name]; inst != nil {
			inst.State, inst.Updated = state, time.Now()
		}
		return nil
	})
}
