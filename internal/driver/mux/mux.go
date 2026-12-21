// Package mux runs each service of an instance on the driver that owns it:
// native for the services the instance record says, compose for the rest.
package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/driver/compose"
	"github.com/mbroadhead/holt/internal/registry"
)

type Mux struct {
	Compose driver.Driver
	Native  driver.Driver
}

func (Mux) Name() string { return "compose+native" }

func native(inst *registry.Instance, svc string) bool { return inst.Drivers[svc] == "native" }

// composeNeeded: inst may hold compose resources. An instance whose every
// service is native, and that never had a compose file, needs no Docker.
func composeNeeded(inst *registry.Instance) bool {
	if compose.HasFile(inst) || len(inst.Services) == 0 {
		return true
	}
	for svc := range inst.Services {
		if !native(inst, svc) && inst.Shared[svc] == "" {
			return true
		}
	}
	return len(inst.Compose) > 0
}

func (m Mux) Up(ctx context.Context, inst *registry.Instance, spec driver.Spec) error {
	var nat, rest driver.Spec
	rest = spec
	rest.Services = nil
	for _, s := range spec.Services {
		if s.Driver == "native" {
			nat.Services = append(nat.Services, s)
		} else {
			rest.Services = append(rest.Services, s)
		}
	}
	if spec.Restore != nil {
		nr, cr := *spec.Restore, *spec.Restore
		nr.Services, cr.Services = nil, nil
		for _, svc := range spec.Restore.Services {
			if slices.ContainsFunc(nat.Services, func(s catalog.Resolved) bool { return s.Name == svc }) {
				nr.Services = append(nr.Services, svc)
			} else {
				cr.Services = append(cr.Services, svc)
			}
		}
		nat.Restore, rest.Restore = &nr, &cr
		if len(cr.Services) == 0 {
			rest.Restore = nil
		}
	}
	// Native first: compose apps wait on nothing native, but start fastest once it is up.
	nat.Prune = spec.Prune
	if (len(nat.Services) > 0 || spec.Prune) && spec.Config == nil {
		if err := m.Native.Up(ctx, inst, nat); err != nil {
			return err
		}
	}
	if len(rest.Services) > 0 || len(rest.Apps) > 0 || len(rest.Files) > 0 || len(rest.Components) > 0 {
		return m.Compose.Up(ctx, inst, rest)
	}
	if spec.Config != nil {
		return nil
	}
	// Every service moved to native: stop what compose ran for it; volumes stay until destroy.
	return m.Compose.Down(ctx, inst)
}

func (m Mux) Down(ctx context.Context, inst *registry.Instance) error {
	return errors.Join(m.Native.Down(ctx, inst), m.Compose.Down(ctx, inst))
}

func (m Mux) Destroy(ctx context.Context, inst *registry.Instance) error {
	err := m.Native.Destroy(ctx, inst)
	if composeNeeded(inst) {
		err = errors.Join(err, m.Compose.Destroy(ctx, inst))
	}
	return err
}

func (m Mux) Status(ctx context.Context, inst *registry.Instance) ([]driver.ServiceStatus, error) {
	a, err := m.Native.Status(ctx, inst)
	if err != nil {
		return nil, err
	}
	b, err := m.Compose.Status(ctx, inst)
	all := append(a, b...)
	slices.SortFunc(all, func(x, y driver.ServiceStatus) int { return strings.Compare(x.Service, y.Service) })
	return all, err
}

// Instances is both drivers' instances. Without Docker, compose's are
// skipped with a warning: prune then cleans up less, never more.
func (m Mux) Instances(ctx context.Context) ([]string, error) {
	a, err := m.Native.Instances(ctx)
	if err != nil {
		return nil, err
	}
	b, err := m.Compose.Instances(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "holt: warning: compose instances not listed: %v\n", err)
	}
	return union(a, b), nil
}

func union(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

func (m Mux) Snapshot(ctx context.Context, inst *registry.Instance, name string, services []string) ([]string, error) {
	var nat, rest []string
	for _, svc := range services {
		if native(inst, svc) {
			nat = append(nat, svc)
		} else {
			rest = append(rest, svc)
		}
	}
	var copied []string
	for _, part := range []struct {
		d    driver.Driver
		svcs []string
	}{{m.Native, nat}, {m.Compose, rest}} {
		if len(part.svcs) == 0 {
			continue
		}
		s, ok := part.d.(driver.Snapshotter)
		if !ok {
			return copied, fmt.Errorf("the %s driver cannot take snapshots", part.d.Name())
		}
		got, err := s.Snapshot(ctx, inst, name, part.svcs)
		copied = append(copied, got...)
		if err != nil {
			return copied, err
		}
	}
	return copied, nil
}

// DeleteSnapshot deletes both drivers' data. Without Docker, compose's
// volumes stay, with a warning: they are labeled, so a later prune finds them.
func (m Mux) DeleteSnapshot(ctx context.Context, name string) error {
	if s, ok := m.Native.(driver.Snapshotter); ok {
		if err := s.DeleteSnapshot(ctx, name); err != nil {
			return err
		}
	}
	if s, ok := m.Compose.(driver.Snapshotter); ok {
		if err := s.DeleteSnapshot(ctx, name); err != nil {
			fmt.Fprintf(os.Stderr, "holt: warning: compose volumes of snapshot %s not deleted: %v\n", name, err)
		}
	}
	return nil
}

func (m Mux) Snapshots(ctx context.Context) ([]string, error) {
	var out []string
	for _, d := range []driver.Driver{m.Native, m.Compose} {
		s, ok := d.(driver.Snapshotter)
		if !ok {
			continue
		}
		got, err := s.Snapshots(ctx)
		if err != nil && d == m.Compose {
			fmt.Fprintf(os.Stderr, "holt: warning: compose snapshots not listed: %v\n", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		out = union(out, got)
	}
	return out, nil
}

// Compose-only capabilities: compose_files, shared servers, usage.

func (m Mux) Published(ctx context.Context, sets [][]string, profiles []string, env map[string]string) (map[string][]int, error) {
	if i, ok := m.Compose.(driver.Importer); ok {
		return i.Published(ctx, sets, profiles, env)
	}
	return nil, fmt.Errorf("the %s driver cannot run compose_files", m.Compose.Name())
}

func (m Mux) SQL(ctx context.Context, inst *registry.Instance, service, sql string) ([]string, error) {
	if native(inst, service) {
		return nil, fmt.Errorf("%s runs %s natively; holt runs SQL on compose postgres only", inst.Name, service)
	}
	if s, ok := m.Compose.(driver.SQLRunner); ok {
		return s.SQL(ctx, inst, service, sql)
	}
	return nil, fmt.Errorf("the %s driver cannot run SQL", m.Compose.Name())
}

func (m Mux) CloneDatabases(ctx context.Context, from, to *registry.Instance) ([]string, error) {
	if native(from, "postgres") || native(to, "postgres") {
		// shortcut: native clone would be pg_dump | psql or a data-dir copy; build when asked.
		return nil, fmt.Errorf("seed strategy clone needs compose postgres on %s and %s", from.Name, to.Name)
	}
	if c, ok := m.Compose.(driver.Cloner); ok {
		return c.CloneDatabases(ctx, from, to)
	}
	return nil, fmt.Errorf("the %s driver cannot clone databases", m.Compose.Name())
}

// shortcut: native processes are not measured; top and du show containers only.
func (m Mux) Memory(ctx context.Context) ([]driver.Usage, int64, error) {
	if mt, ok := m.Compose.(driver.Meter); ok {
		return mt.Memory(ctx)
	}
	return nil, 0, fmt.Errorf("the %s driver cannot measure usage", m.Compose.Name())
}

func (m Mux) Disk(ctx context.Context, insts []*registry.Instance) ([]driver.Usage, int64, error) {
	if mt, ok := m.Compose.(driver.Meter); ok {
		return mt.Disk(ctx, insts)
	}
	return nil, 0, fmt.Errorf("the %s driver cannot measure usage", m.Compose.Name())
}

// LogsCommand: the services named, or all, must be on one driver.
func (m Mux) LogsCommand(inst *registry.Instance, services []string, follow bool) ([]string, error) {
	nat, rest := 0, 0
	check := services
	if len(check) == 0 {
		for svc := range inst.Services {
			check = append(check, svc)
		}
	}
	for _, svc := range check {
		if native(inst, svc) {
			nat++
		} else {
			rest++
		}
	}
	containers := rest > 0 || len(inst.Compose) > 0 || (len(services) == 0 && hasApps(inst))
	d := m.Compose
	switch {
	case nat > 0 && len(services) > 0 && rest > 0, nat > 0 && len(services) == 0 && containers:
		return nil, fmt.Errorf("%s runs some services natively and some in containers; name the services to see logs of one kind", inst.Name)
	case nat > 0:
		d = m.Native
	}
	c, ok := d.(driver.Console)
	if !ok {
		return nil, fmt.Errorf("the %s driver has no logs", d.Name())
	}
	return c.LogsCommand(inst, services, follow)
}

func hasApps(inst *registry.Instance) bool {
	for _, mem := range inst.Members {
		if mem.AppPort != 0 {
			return true
		}
	}
	return false
}

func (m Mux) ExecCommand(inst *registry.Instance, service string, cmd []string, tty bool) ([]string, error) {
	d := m.Compose
	if native(inst, service) {
		d = m.Native
	}
	c, ok := d.(driver.Console)
	if !ok {
		return nil, fmt.Errorf("the %s driver has no shell", d.Name())
	}
	return c.ExecCommand(inst, service, cmd, tty)
}
