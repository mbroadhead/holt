package orchestrator

import (
	"context"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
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

var labelRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// SnapshotID is a snapshot's key and data name: the group alone for its
// default snapshot, group.label for a named one. Group names have no dots.
func SnapshotID(group, label string) (string, error) {
	if label == "" {
		return group, nil
	}
	if !labelRE.MatchString(label) {
		return "", fmt.Errorf("snapshot name %q: use lowercase letters, digits and dashes", label)
	}
	return group + "." + label, nil
}

// SnapshotGroup splits a snapshot id into its workspace or project and its label.
func SnapshotGroup(id string) (group, label string) {
	group, label, _ = strings.Cut(id, ".")
	return group, label
}

// Snapshot saves the data of a workspace's (or project's) main instance, so
// new instances start from it instead of from empty: by default with no
// label, or with holt up --from label. refresh replaces one.
func (o Orchestrator) Snapshot(ctx context.Context, group, label string, refresh bool) (*registry.Snapshot, error) {
	s, err := o.snapshotter()
	if err != nil {
		return nil, err
	}
	name, err := SnapshotID(group, label)
	if err != nil {
		return nil, err
	}
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	if reg.Snapshots[name] != nil && !refresh {
		return nil, fmt.Errorf("snapshot %s already exists; holt snapshot %s %s --refresh replaces it", name, group, label)
	}
	from := mainOf(reg, group)
	if from == nil {
		return nil, fmt.Errorf("%s has no main-checkout instance to snapshot: holt up in its main checkout first", group)
	}
	if !from.SetUp {
		return nil, fmt.Errorf("%s is not set up yet: its first holt up has not finished", from.Name)
	}
	// The main checkout's config names the compose_files volumes, and copying
	// them needs a person's approval first.
	plan, err := ResolveInstance(from)
	if err != nil {
		return nil, err
	}
	if err := approve(plan, true); err != nil {
		return nil, err
	}
	// Unrecorded while copying, so a failed refresh never leaves half a snapshot in use.
	if err := registry.Update(func(r *registry.Registry) error {
		delete(r.Snapshots, name)
		return nil
	}); err != nil {
		return nil, err
	}
	var services []string
	for _, svc := range slices.Sorted(maps.Keys(from.Services)) {
		if from.Shared[svc] == "" {
			services = append(services, svc)
		}
	}
	var copied []string
	if len(services)+len(plan.Volumes) > 0 {
		// A compose_files volume is holt-<instance>_<key>, as a service's is, so the driver copies both alike.
		if copied, err = s.Snapshot(ctx, from, name, slices.Concat(services, plan.Volumes)); err != nil {
			return nil, err
		}
	}
	snap := &registry.Snapshot{Name: name, From: from.Name, Services: map[string]string{}, Done: maps.Clone(from.Done), Created: time.Now()}
	for _, svc := range copied {
		if slices.Contains(plan.Volumes, svc) {
			snap.Volumes = append(snap.Volumes, svc)
			continue
		}
		snap.Services[svc] = from.Services[svc]
		if d := from.Drivers[svc]; d != "" {
			if snap.Drivers == nil {
				snap.Drivers = map[string]string{}
			}
			snap.Drivers[svc] = d
		}
	}
	for _, svc := range slices.Sorted(maps.Keys(from.Shared)) {
		srv := reg.Servers[from.Shared[svc]]
		n, err := o.snapshotShared(ctx, from, srv, name)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			snap.Services[svc] = from.Services[svc]
			if snap.Shared == nil {
				snap.Shared = map[string]string{}
			}
			snap.Shared[svc] = srv.Name
		}
	}
	return snap, registry.Update(func(r *registry.Registry) error {
		r.Snapshots[name] = snap
		return nil
	})
}

// SnapshotRm deletes a snapshot's record and data. Instances made from it keep theirs.
func (o Orchestrator) SnapshotRm(ctx context.Context, group, label string) error {
	_, err := o.snapshotter()
	if err != nil {
		return err
	}
	name, err := SnapshotID(group, label)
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
	return o.deleteSnapshot(ctx, name)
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

// restoreOf is what a new instance restores from its workspace's snapshot,
// the default one or the one labeled: each service whose version matches,
// and each of volumes, its compose_files volumes, the snapshot holds.
// It also gives the instance the snapshot's finished once-steps.
func restoreOf(inst *registry.Instance, label string, volumes []string) (*driver.Restore, error) {
	name, err := SnapshotID(Group(inst), label)
	if err != nil {
		return nil, err
	}
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	snap := reg.Snapshots[name]
	if snap == nil {
		if label != "" {
			return nil, fmt.Errorf("no snapshot %s: holt snapshot ls lists them", name)
		}
		return nil, nil
	}
	r := &driver.Restore{Name: snap.Name}
	for _, svc := range slices.Sorted(maps.Keys(snap.Services)) {
		switch v := inst.Services[svc]; {
		case inst.Shared[svc] != snap.Shared[svc]:
			warn("%s starts empty: snapshot %s holds it %s, this instance runs it %s", svc, snap.Name, isolation(snap.Shared[svc]), isolation(inst.Shared[svc]))
		case inst.Drivers[svc] != snap.Drivers[svc]:
			warn("%s starts empty: snapshot %s holds its %s data, this instance runs it %s", svc, snap.Name, driverName(snap.Drivers[svc]), driverName(inst.Drivers[svc]))
		case v == snap.Services[svc]:
			r.Services = append(r.Services, svc)
		case v == "":
		default:
			warn("%s starts empty: snapshot %s holds version %s, this instance runs %s", svc, snap.Name, snap.Services[svc], v)
		}
	}
	for _, v := range snap.Volumes {
		if slices.Contains(volumes, v) {
			r.Services = append(r.Services, v)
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

func driverName(d string) string {
	if d == "" {
		return "compose"
	}
	return d
}

func isolation(server string) string {
	if server == "" {
		return "dedicated"
	}
	return "on shared server " + server
}

func restored(r *driver.Restore) {
	for _, svc := range r.Services {
		fmt.Fprintf(os.Stderr, "holt: restored %s from snapshot %s\n", svc, r.Name)
	}
}
