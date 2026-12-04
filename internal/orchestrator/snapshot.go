package orchestrator

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

func (o Orchestrator) snapshotter() (driver.Snapshotter, error) {
	if s, ok := o.Driver.(driver.Snapshotter); ok {
		return s, nil
	}
	return nil, fmt.Errorf("the %s driver cannot take snapshots", o.Driver.Name())
}

// mainOf is the main checkout's instance of a workspace or project.
func mainOf(reg *registry.Registry, group string) *registry.Instance {
	for _, inst := range reg.Instances {
		if inst.Main && Group(inst) == group {
			return inst
		}
	}
	return nil
}

// Snapshot saves the data of a workspace's (or project's) main instance, so
// new instances start from it instead of from empty. refresh replaces one.
func (o Orchestrator) Snapshot(ctx context.Context, name string, refresh bool) (*registry.Snapshot, error) {
	s, err := o.snapshotter()
	if err != nil {
		return nil, err
	}
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	if reg.Snapshots[name] != nil && !refresh {
		return nil, fmt.Errorf("%s already has a snapshot; holt snapshot %s --refresh replaces it", name, name)
	}
	from := mainOf(reg, name)
	if from == nil {
		return nil, fmt.Errorf("%s has no main-checkout instance to snapshot: holt up in its main checkout first", name)
	}
	if !from.SetUp {
		return nil, fmt.Errorf("%s is not set up yet: its first holt up has not finished", from.Name)
	}
	// Unrecorded while copying, so a failed refresh never leaves half a snapshot in use.
	if err := registry.Update(func(r *registry.Registry) error {
		delete(r.Snapshots, name)
		return nil
	}); err != nil {
		return nil, err
	}
	services := slices.Sorted(maps.Keys(from.Services))
	copied, err := s.Snapshot(ctx, from, name, services)
	if err != nil {
		return nil, err
	}
	snap := &registry.Snapshot{Name: name, From: from.Name, Services: map[string]string{}, Done: maps.Clone(from.Done), Created: time.Now()}
	for _, svc := range copied {
		snap.Services[svc] = from.Services[svc]
	}
	return snap, registry.Update(func(r *registry.Registry) error {
		r.Snapshots[name] = snap
		return nil
	})
}

// SnapshotRm deletes a snapshot's record and data. Instances made from it keep theirs.
func (o Orchestrator) SnapshotRm(ctx context.Context, name string) error {
	s, err := o.snapshotter()
	if err != nil {
		return err
	}
	reg, err := registry.Read()
	if err != nil {
		return err
	}
	if reg.Snapshots[name] == nil {
		return fmt.Errorf("no snapshot %q: holt snapshot ls lists them", name)
	}
	if err := registry.Update(func(r *registry.Registry) error {
		delete(r.Snapshots, name)
		return nil
	}); err != nil {
		return err
	}
	return s.DeleteSnapshot(ctx, name)
}

// Snapshots lists the recorded snapshots by name.
func Snapshots() ([]*registry.Snapshot, error) {
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	list := slices.Collect(maps.Values(reg.Snapshots))
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

// restoreOf is what a new instance restores from its workspace's snapshot:
// each service whose version matches. It also gives the instance the
// snapshot's finished once-steps.
func restoreOf(inst *registry.Instance) (*driver.Restore, error) {
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	snap := reg.Snapshots[Group(inst)]
	if snap == nil {
		return nil, nil
	}
	r := &driver.Restore{Name: snap.Name}
	for _, svc := range slices.Sorted(maps.Keys(snap.Services)) {
		switch v := inst.Services[svc]; v {
		case snap.Services[svc]:
			r.Services = append(r.Services, svc)
		case "":
		default:
			warn("%s starts empty: snapshot %s holds version %s, this instance runs %s", svc, snap.Name, snap.Services[svc], v)
		}
	}
	if len(r.Services) == 0 {
		return nil, nil
	}
	inst.Done = maps.Clone(snap.Done)
	return r, registry.Update(func(r *registry.Registry) error {
		if cur := r.Instances[inst.Name]; cur != nil {
			cur.Done = maps.Clone(snap.Done)
		}
		return nil
	})
}

func restored(r *driver.Restore) {
	for _, svc := range r.Services {
		fmt.Fprintf(os.Stderr, "holt: restored %s from snapshot %s\n", svc, r.Name)
	}
}
