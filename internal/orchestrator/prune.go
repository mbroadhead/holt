package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"

	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

// PruneItem is one thing prune removes, or would remove.
type PruneItem struct {
	Kind   string `json:"kind"` // instance, orphan, state
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Stale lists instances whose checkout is gone: the directory is missing,
// or is no longer the top of a git checkout.
func Stale(reg *registry.Registry) []*registry.Instance {
	var out []*registry.Instance
	for _, inst := range reg.Instances {
		if staleReason(inst) != "" {
			out = append(out, inst)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func staleReason(inst *registry.Instance) string {
	if _, err := os.Stat(inst.Root); errors.Is(err, os.ErrNotExist) {
		return "checkout " + inst.Root + " is gone"
	}
	if id, err := gitwt.Identify(inst.Root); err != nil || id.Root != inst.Root {
		return inst.Root + " is no longer a git checkout"
	}
	return ""
}

// Prune finds instances whose checkout is gone, Docker resources from this
// registry's state dir that no instance owns, and state dirs no instance
// owns. With apply it removes them; otherwise it only reports. Every
// removal re-reads the registry first, so an instance adopted meanwhile is kept.
func (o Orchestrator) Prune(ctx context.Context, apply bool) ([]PruneItem, error) {
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	var items []PruneItem
	for _, inst := range Stale(reg) {
		items = append(items, PruneItem{"instance", inst.Name, staleReason(inst)})
	}
	owned, err := o.Driver.Instances(ctx)
	if err != nil {
		return nil, err
	}
	orphan := map[string]bool{}
	for _, name := range owned {
		if reg.Instances[name] == nil {
			orphan[name] = true
			items = append(items, PruneItem{"orphan", name, "containers or volumes with no instance in the registry"})
		}
	}
	dirs, _ := os.ReadDir(filepath.Join(registry.StateDir(), "instances"))
	for _, d := range dirs {
		if d.IsDir() && reg.Instances[d.Name()] == nil && !orphan[d.Name()] {
			items = append(items, PruneItem{"state", d.Name(), "state dir with no instance in the registry"})
		}
	}
	if !apply {
		return items, nil
	}

	for _, it := range items {
		now, err := registry.Read()
		if err != nil {
			return items, err
		}
		switch it.Kind {
		case "instance":
			if inst := now.Instances[it.Name]; inst != nil && staleReason(inst) != "" {
				if _, err := o.Destroy(ctx, Target{Instance: it.Name}); err != nil {
					return items, err
				}
			}
		case "orphan", "state":
			if now.Instances[it.Name] != nil {
				continue // adopted since the scan
			}
			if it.Kind == "orphan" {
				if err := o.Driver.Destroy(ctx, &registry.Instance{Name: it.Name}); err != nil {
					return items, err
				}
			}
			if err := os.RemoveAll(registry.InstanceDir(it.Name)); err != nil {
				return items, err
			}
		}
	}
	// Drop routes for instances the registry no longer has.
	if o.Router != nil {
		if now, err := registry.Read(); err == nil {
			if err := o.Router.Rebuild(ctx, router.Routes(now)); err != nil && !errors.Is(err, router.ErrDown) {
				warn("routes not rebuilt: %v", err)
			}
		}
	}
	return items, nil
}
