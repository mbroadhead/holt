package orchestrator

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
	"github.com/mbroadhead/holt/internal/workspace"
)

// PruneItem is one thing prune removes, or would remove.
type PruneItem struct {
	Kind   string `json:"kind"` // instance, orphan, state, snapshot, server, dataset
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Stale lists instances whose checkout is gone: the directory is missing,
// or is no longer the top of a git checkout. A kept one (holt keep) is
// never stale: only holt destroy removes it.
func Stale(reg *registry.Registry) []*registry.Instance {
	var out []*registry.Instance
	for _, inst := range reg.Instances {
		if !inst.Keep && staleReason(inst) != "" {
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
	real, _ := filepath.EvalSymlinks(inst.Root) // as git names it; the record may not
	if id, err := gitwt.Identify(inst.Root); err != nil || id.Root != inst.Root && id.Root != real {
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
		if reg.Instances[name] == nil && reg.Servers[name] == nil {
			orphan[name] = true
			items = append(items, PruneItem{"orphan", name, "containers or volumes with no instance in the registry"})
		}
	}
	dirs, _ := os.ReadDir(filepath.Join(registry.StateDir(), "instances"))
	for _, d := range dirs {
		if d.IsDir() && reg.Instances[d.Name()] == nil && reg.Servers[d.Name()] == nil && !orphan[d.Name()] {
			items = append(items, PruneItem{"state", d.Name(), "state dir with no instance in the registry"})
		}
	}
	items = append(items, o.unusedSnapshots(ctx, reg)...)
	items = append(items, unusedDownloads()...)
	stale := map[string]bool{}
	for _, inst := range Stale(reg) {
		stale[inst.Name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(reg.Servers)) {
		used := false
		for _, inst := range reg.Instances {
			used = used || (!stale[inst.Name] && slices.Contains(serversOf(inst), name))
		}
		if !used {
			items = append(items, PruneItem{"server", name, "shared server no instance is left to use"})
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
		case "snapshot":
			if now.Snapshots[it.Name] != nil && inUse(now, it.Name) {
				continue // an instance of it appeared since the scan
			}
			if err := registry.Update(func(r *registry.Registry) error {
				delete(r.Snapshots, it.Name)
				return nil
			}); err != nil {
				return items, err
			}
			if err := o.deleteSnapshot(ctx, it.Name); err != nil {
				return items, err
			}
		case "server":
			srv := now.Servers[it.Name]
			if srv == nil || serverInUse(now, it.Name) {
				continue
			}
			if err := o.Driver.Destroy(ctx, srv.Instance()); err != nil {
				return items, err
			}
			if err := os.RemoveAll(registry.InstanceDir(it.Name)); err != nil {
				return items, err
			}
			if err := registry.Update(func(r *registry.Registry) error {
				delete(r.Servers, it.Name)
				return nil
			}); err != nil {
				return items, err
			}
		case "dataset":
			if err := os.Remove(filepath.Join(downloads(), it.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return items, err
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
			if err := o.Router.Rebuild(ctx, router.Routes(now)); err != nil && !errors.Is(err, router.ErrDown) && !errors.Is(err, router.ErrForeign) {
				warn("routes not rebuilt: %v", err)
			}
		}
	}
	return items, nil
}

// unusedSnapshots are snapshots no instance of their workspace or project
// remains to use, and snapshot data with no record.
func (o Orchestrator) unusedSnapshots(ctx context.Context, reg *registry.Registry) []PruneItem {
	var items []PruneItem
	for _, name := range slices.Sorted(maps.Keys(reg.Snapshots)) {
		if !inUse(reg, name) {
			g, _ := SnapshotGroup(name)
			items = append(items, PruneItem{"snapshot", name, "no instance of " + g + " is left to use it"})
		}
	}
	s, ok := o.Driver.(driver.Snapshotter)
	if !ok {
		return items
	}
	held, err := s.Snapshots(ctx)
	if err != nil {
		warn("snapshots not checked: %v", err)
	}
	for _, name := range held {
		if reg.Snapshots[name] == nil {
			items = append(items, PruneItem{"snapshot", name, "snapshot data with no record, such as from a failed refresh"})
		}
	}
	return items
}

// downloads is where dataset downloads are kept, by sha256.
func downloads() string { return filepath.Join(registry.StateDir(), "datasets") }

// unusedDownloads are dataset downloads no workspace file names, and parts a
// failed download left. With a workspace file that does not load, none are
// listed: its datasets cannot be read, so nothing is known to be unused.
func unusedDownloads() []PruneItem {
	files, _ := os.ReadDir(downloads())
	if len(files) == 0 {
		return nil
	}
	all, err := workspace.All()
	if c, cerr := config.Load(); err == nil {
		err = cerr
		// All skips a remote source that is fetched but unusable (edited,
		// say), whose workspaces may still name downloads.
		for _, src := range c.Sources() {
			if err != nil || !src.Remote() {
				continue
			}
			if _, _, ferr := src.Fetched(); ferr != nil && !errors.Is(ferr, config.ErrNotFetched) {
				err = ferr
			}
		}
	}
	if err != nil {
		warn("dataset downloads not checked: %v", err)
		return nil
	}
	named := map[string]bool{}
	for _, ws := range all {
		for _, d := range ws.Datasets {
			named[d.SHA256] = true
		}
	}
	var items []PruneItem
	for _, f := range files {
		switch {
		case strings.HasSuffix(f.Name(), ".part"):
			// A recent one may be a download still running.
			if info, err := f.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				items = append(items, PruneItem{"dataset", f.Name(), "part of a download that did not finish"})
			}
		case !named[f.Name()]:
			items = append(items, PruneItem{"dataset", f.Name(), "download no workspace file names"})
		}
	}
	return items
}

func inUse(reg *registry.Registry, name string) bool {
	for _, inst := range reg.Instances {
		if g, _ := SnapshotGroup(name); Group(inst) == g && staleReason(inst) == "" {
			return true
		}
	}
	return false
}
