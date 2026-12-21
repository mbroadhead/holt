package orchestrator

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/registry"
)

// isolation: shared runs one server per workspace or project and version;
// each instance owns the databases named from its registry.DBPrefix. A
// snapshot of such a service is a set of template databases on the server,
// and a new instance's databases are CREATE DATABASE ... TEMPLATE copies of
// them, which take seconds and share nothing on disk with the dedicated mode.

// sharedOf reads isolation from each layer of service options, later layers
// winning, and returns the services that are shared.
func sharedOf(layers ...map[string]manifest.ServiceOpts) (map[string]bool, error) {
	iso := map[string]string{}
	for _, l := range layers {
		for name, o := range l {
			if o.Isolation != "" {
				iso[name] = o.Isolation
			}
		}
	}
	shared := map[string]bool{}
	for name, mode := range iso {
		switch {
		case mode == "dedicated":
		case mode != "shared":
			return nil, fmt.Errorf("service %s: isolation %q: use dedicated or shared", name, mode)
		case name != "postgres":
			// Redis would separate instances only by database number, sharing
			// pub/sub, FLUSHALL and eviction; a dedicated one costs ~10 MB.
			return nil, fmt.Errorf("service %s: only postgres can be shared", name)
		default:
			shared[name] = true
		}
	}
	return shared, nil
}

func serverName(group, service, version string) string {
	return group + "--" + service + "-" + gitwt.Slug(version) // a slug never holds "--"
}

func (o Orchestrator) sql() (driver.SQLRunner, error) {
	if s, ok := o.Driver.(driver.SQLRunner); ok {
		return s, nil
	}
	return nil, fmt.Errorf("the %s driver cannot run shared servers", o.Driver.Name())
}

// serversOf is the shared servers inst has databases on: the ones it uses,
// and those of components that are off, whose data stays until destroy.
func serversOf(inst *registry.Instance) []string {
	names := slices.Collect(maps.Values(inst.Shared))
	if len(inst.Off) > 0 {
		names = append(names, inst.Checked...)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// ensureServers starts these shared servers; up waits for health.
func (o Orchestrator) ensureServers(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	reg, err := registry.Read()
	if err != nil {
		return err
	}
	for _, name := range names {
		srv := reg.Servers[name]
		if srv == nil {
			return fmt.Errorf("shared server %s is not in the registry: holt up again", name)
		}
		svcs, err := catalog.Resolve(map[string]string{srv.Service: srv.Version})
		if err != nil {
			return err
		}
		if err := o.Driver.Up(ctx, srv.Instance(), driver.Spec{Services: svcs}); err != nil {
			return fmt.Errorf("shared server %s: %w", name, err)
		}
	}
	return nil
}

func ident(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

const (
	listDBs       = "select datname from pg_database where not datistemplate and datname <> 'postgres' order by 1"
	listTemplates = `select datname from pg_database where datname like 'holtsnap\_%' order by 1`
)

func templatePrefix(snapshot string) string {
	return "holtsnap_" + registry.DBPrefix(gitwt.Slug(snapshot)) + "__"
}

func checkName(db string) error {
	if len(db) > 63 {
		return fmt.Errorf("database name %s is longer than postgres's 63 bytes; use a shorter branch or snapshot name", db)
	}
	return nil
}

// owned is the databases on srv that belong to inst: named from its prefix,
// and from no longer prefix of another instance on the server.
func (o Orchestrator) owned(ctx context.Context, srv *registry.Server, inst *registry.Instance) ([]string, error) {
	s, err := o.sql()
	if err != nil {
		return nil, err
	}
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	var prefixes []string
	for _, i := range reg.Instances {
		if slices.Contains(serversOf(i), srv.Name) {
			prefixes = append(prefixes, registry.DBPrefix(i.Name))
		}
	}
	mine := registry.DBPrefix(inst.Name)
	if !slices.Contains(prefixes, mine) {
		prefixes = append(prefixes, mine)
	}
	dbs, err := s.SQL(ctx, srv.Instance(), srv.Service, listDBs)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, db := range dbs {
		owner := ""
		for _, p := range prefixes {
			if (db == p || strings.HasPrefix(db, p+"_")) && len(p) > len(owner) {
				owner = p
			}
		}
		if owner == mine {
			out = append(out, db)
		}
	}
	return out, nil
}

// unchecked is inst's shared servers its database prefix was never found
// free on: what matches it there may be another instance's.
func unchecked(inst *registry.Instance) []string {
	if inst.Claimed {
		return nil
	}
	var out []string
	for _, name := range slices.Sorted(maps.Values(inst.Shared)) {
		if !slices.Contains(inst.Checked, name) {
			out = append(out, name)
		}
	}
	return slices.Compact(out)
}

// checkPrefixFree refuses an instance whose database prefix already names
// databases on servers, shared servers it has made none on yet: they are
// another instance's, such as main's myapp_development for a branch named
// development, and the instance would take them over, and drop them on destroy.
func (o Orchestrator) checkPrefixFree(ctx context.Context, inst *registry.Instance, servers []string) error {
	reg, err := registry.Read()
	if err != nil {
		return err
	}
	for _, name := range servers {
		dbs, err := o.owned(ctx, reg.Servers[name], inst)
		if err != nil {
			return err
		}
		if len(dbs) > 0 {
			return fmt.Errorf("%s's databases on %s would include %s, which it did not make: another instance's, whose names start like this one's; run it under another name (holt up --label <name>), or drop them if a failed first up left them", inst.Name, name, strings.Join(dbs, ", "))
		}
	}
	return nil
}

// copyDB makes dst a copy of src. Postgres refuses while anything is
// connected to src, so connections are ended first, and the copy retried
// in case an app reconnects in between.
func copyDB(ctx context.Context, s driver.SQLRunner, srv *registry.Server, src, dst string) error {
	if err := checkName(dst); err != nil {
		return err
	}
	inst := srv.Instance()
	var err error
	for try := 0; try < 5; try++ {
		s.SQL(ctx, inst, srv.Service, fmt.Sprintf("select pg_terminate_backend(pid) from pg_stat_activity where datname = '%s' and pid <> pg_backend_pid()", strings.ReplaceAll(src, "'", "''")))
		if _, err = s.SQL(ctx, inst, srv.Service, fmt.Sprintf("create database %s template %s", ident(dst), ident(src))); err == nil {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("copying %s to %s: %w", src, dst, err)
}

// snapshotShared replaces snapshot name's templates of from's databases on
// its server, and returns their count.
func (o Orchestrator) snapshotShared(ctx context.Context, from *registry.Instance, srv *registry.Server, name string) (int, error) {
	s, err := o.sql()
	if err != nil {
		return 0, err
	}
	if err := o.dropTemplates(ctx, srv, name); err != nil {
		return 0, err
	}
	dbs, err := o.owned(ctx, srv, from)
	if err != nil {
		return 0, err
	}
	prefix, tp := registry.DBPrefix(from.Name), templatePrefix(name)
	for _, db := range dbs {
		t := tp + strings.TrimPrefix(strings.TrimPrefix(db, prefix), "_")
		if err := copyDB(ctx, s, srv, db, t); err != nil {
			return 0, err
		}
		// A template nothing connects to, so copies of it never wait.
		if _, err := s.SQL(ctx, srv.Instance(), srv.Service, fmt.Sprintf("alter database %s with is_template true allow_connections false", ident(t))); err != nil {
			return 0, err
		}
	}
	return len(dbs), nil
}

// restoreShared creates inst's databases from snapshot name's templates.
// One inst already has is kept.
func (o Orchestrator) restoreShared(ctx context.Context, inst *registry.Instance, srv *registry.Server, name string) error {
	s, err := o.sql()
	if err != nil {
		return err
	}
	all, err := s.SQL(ctx, srv.Instance(), srv.Service, listTemplates)
	if err != nil {
		return err
	}
	have, err := s.SQL(ctx, srv.Instance(), srv.Service, listDBs)
	if err != nil {
		return err
	}
	tp, prefix := templatePrefix(name), registry.DBPrefix(inst.Name)
	for _, t := range all {
		suffix, ok := strings.CutPrefix(t, tp)
		if !ok {
			continue
		}
		db := prefix
		if suffix != "" {
			db += "_" + suffix
		}
		if slices.Contains(have, db) {
			warn("%s already exists, so it was not restored from snapshot %s", db, name)
			continue
		}
		if err := copyDB(ctx, s, srv, t, db); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "holt: restored %s from snapshot %s\n", db, name)
	}
	return nil
}

// cloneShared is seed strategy clone on a shared server: from's databases,
// renamed to inst's prefix, as template copies.
func (o Orchestrator) cloneShared(ctx context.Context, from, inst *registry.Instance, srv *registry.Server) error {
	s, err := o.sql()
	if err != nil {
		return err
	}
	dbs, err := o.owned(ctx, srv, from)
	if err != nil {
		return err
	}
	have, err := o.owned(ctx, srv, inst)
	if err != nil {
		return err
	}
	src, dst := registry.DBPrefix(from.Name), registry.DBPrefix(inst.Name)
	for _, db := range dbs {
		target := dst + strings.TrimPrefix(db, src)
		if slices.Contains(have, target) {
			continue
		}
		if err := copyDB(ctx, s, srv, db, target); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "holt: cloned %s from %s\n", target, db)
	}
	return nil
}

func (o Orchestrator) dropTemplates(ctx context.Context, srv *registry.Server, name string) error {
	s, err := o.sql()
	if err != nil {
		return err
	}
	all, err := s.SQL(ctx, srv.Instance(), srv.Service, listTemplates)
	if err != nil {
		return err
	}
	for _, t := range all {
		if !strings.HasPrefix(t, templatePrefix(name)) {
			continue
		}
		if _, err := s.SQL(ctx, srv.Instance(), srv.Service, fmt.Sprintf("alter database %s with is_template false", ident(t))); err != nil {
			return err
		}
		if _, err := s.SQL(ctx, srv.Instance(), srv.Service, "drop database if exists "+ident(t)); err != nil {
			return err
		}
	}
	return nil
}

// dropShared drops inst's databases on every shared server it has some on.
func (o Orchestrator) dropShared(ctx context.Context, inst *registry.Instance) error {
	reg, err := registry.Read()
	if err != nil {
		return err
	}
	// One no longer in the registry went with its databases.
	names := slices.DeleteFunc(serversOf(inst), func(n string) bool { return reg.Servers[n] == nil })
	if len(names) == 0 {
		return nil
	}
	if err := o.ensureServers(ctx, names); err != nil {
		return err
	}
	s, err := o.sql()
	if err != nil {
		return err
	}
	skip := unchecked(inst)
	for _, name := range names {
		if slices.Contains(skip, name) {
			continue // prefix never checked here: what matches it may be another's (checkPrefixFree)
		}
		srv := reg.Servers[name]
		dbs, err := o.owned(ctx, srv, inst)
		if err != nil {
			return err
		}
		for _, db := range dbs {
			if _, err := s.SQL(ctx, srv.Instance(), srv.Service, "drop database if exists "+ident(db)+" with (force)"); err != nil {
				return err
			}
		}
	}
	return nil
}

// deleteSnapshot deletes a snapshot's data: volumes, and templates on the
// shared servers of its workspace or project.
func (o Orchestrator) deleteSnapshot(ctx context.Context, name string) error {
	if s, ok := o.Driver.(driver.Snapshotter); ok {
		if err := s.DeleteSnapshot(ctx, name); err != nil {
			return err
		}
	}
	reg, err := registry.Read()
	if err != nil {
		return err
	}
	group, _ := SnapshotGroup(name)
	for _, srv := range reg.Servers {
		if srv.Group != group {
			continue
		}
		if err := o.dropTemplates(ctx, srv, name); err != nil {
			warn("templates of snapshot %s on %s not dropped: %v", name, srv.Name, err)
		}
	}
	return nil
}

// serverInUse: an instance still uses the shared server.
func serverInUse(reg *registry.Registry, name string) bool {
	for _, inst := range reg.Instances {
		if slices.Contains(serversOf(inst), name) {
			return true
		}
	}
	return false
}
