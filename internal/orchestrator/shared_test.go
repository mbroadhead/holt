package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/registry"
)

// sqlDriver keeps each shared server's databases and runs the statements
// shared.go sends.
type sqlDriver struct {
	*snapDriver
	dbs map[string]map[string]bool // server -> database -> is a template
}

var (
	createRE = regexp.MustCompile(`^create database "([^"]+)" template "([^"]+)"$`)
	alterRE  = regexp.MustCompile(`^alter database "([^"]+)" with is_template (true|false)`)
	dropRE   = regexp.MustCompile(`^drop database if exists "([^"]+)"`)
)

func (d *sqlDriver) SQL(_ context.Context, inst *registry.Instance, _, sql string) ([]string, error) {
	dbs := d.dbs[inst.Name]
	if dbs == nil {
		dbs = map[string]bool{}
		d.dbs[inst.Name] = dbs
	}
	switch {
	case sql == listDBs || sql == listTemplates:
		var out []string
		for db, tmpl := range dbs {
			if (sql == listDBs && !tmpl) || (sql == listTemplates && strings.HasPrefix(db, "holtsnap_")) {
				out = append(out, db)
			}
		}
		slices.Sort(out)
		return out, nil
	case createRE.MatchString(sql):
		m := createRE.FindStringSubmatch(sql)
		if _, ok := dbs[m[2]]; !ok {
			return nil, fmt.Errorf("no template %s", m[2])
		}
		dbs[m[1]] = false
	case alterRE.MatchString(sql):
		m := alterRE.FindStringSubmatch(sql)
		dbs[m[1]] = m[2] == "true"
	case dropRE.MatchString(sql):
		delete(dbs, dropRE.FindStringSubmatch(sql)[1])
	case strings.HasPrefix(sql, "select pg_terminate_backend"):
	default:
		return nil, fmt.Errorf("unexpected sql %q", sql)
	}
	return nil, nil
}

func TestSharedPostgresTemplateClones(t *testing.T) {
	main, wt := setup(t)
	d := &sqlDriver{snapDriver: &snapDriver{fakeDriver: &fakeDriver{ups: map[string][]string{}}}, dbs: map[string]map[string]bool{}}
	o := Orchestrator{Driver: d}
	ctx := context.Background()
	cfg := []byte("services:\n  postgres: { isolation: shared }\n  redis: {}\n")
	for _, dir := range []string{main, wt} {
		os.WriteFile(filepath.Join(dir, "holt.yml"), cfg, 0o644)
	}

	m, vars, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	const srv = "myapp--postgres-16"
	if m.Shared["postgres"] != srv || !slices.Equal(d.ups[srv], []string{"postgres:16"}) || slices.Contains(d.ups[m.Name], "postgres:16") {
		t.Fatalf("shared %v, ups %v", m.Shared, d.ups)
	}
	reg, _ := registry.Read()
	if m.Ports["postgres"] != reg.Servers[srv].Port {
		t.Fatalf("instance port %d, server port %d", m.Ports["postgres"], reg.Servers[srv].Port)
	}
	if env := fmt.Sprint(vars); !strings.Contains(env, "HOLT_DATABASE myapp}") || !strings.Contains(env, "/myapp_development}") {
		t.Fatalf("env %s", env)
	}
	d.dbs[srv] = map[string]bool{"myapp_development": false, "myapp_test": false}

	if _, err := o.Snapshot(ctx, "myapp", "", false); err != nil {
		t.Fatal(err)
	}
	if !d.dbs[srv]["holtsnap_myapp__development"] || !d.dbs[srv]["holtsnap_myapp__test"] {
		t.Fatalf("templates %v", d.dbs[srv])
	}

	w, vars, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(vars), "HOLT_DATABASE myapp_feat_x}") {
		t.Fatalf("worktree env %v", vars)
	}
	for _, db := range []string{"myapp_feat_x_development", "myapp_feat_x_test"} {
		if _, ok := d.dbs[srv][db]; !ok {
			t.Fatalf("%s not restored: %v", db, d.dbs[srv])
		}
	}
	if !slices.Equal(d.ups[srv], []string{"postgres:16", "postgres:16"}) {
		t.Fatalf("server ups %v", d.ups[srv]) // one per holt up; compose up is idempotent
	}

	// Logs and shells of a shared service go to its server.
	var checked []string
	ready := true
	orig := runCheck
	runCheck = func(argv []string) bool { checked = argv; return ready }
	t.Cleanup(func() { runCheck = orig })
	if argv, _ := o.ShellCommand(Target{Instance: w.Name}, "postgres", nil, true); strings.Join(argv, " ") != "exec "+srv+" postgres true psql -U postgres -d myapp_feat_x_development" {
		t.Fatalf("sh postgres: %v", argv)
	}
	if got := strings.Join(checked, " "); got != "exec "+srv+" postgres false sh -c psql -U postgres -d myapp_feat_x_development -Atc 'select 1'" {
		t.Fatalf("check %s", got)
	}
	ready = false
	if argv, _ := o.ShellCommand(Target{Instance: w.Name}, "postgres", nil, true); strings.Join(argv, " ") != "exec "+srv+" postgres true psql -U postgres" {
		t.Fatalf("sh postgres before the database exists: %v", argv)
	}
	checked = nil
	if argv, _ := o.ShellCommand(Target{Instance: w.Name}, "postgres", []string{"psql", "-l"}, true); checked != nil || strings.Join(argv, " ") != "exec "+srv+" postgres true psql -l" {
		t.Fatalf("a command given still ran the check, or was replaced: %v %v", checked, argv)
	}
	if argv, _ := o.ShellCommand(Target{Instance: w.Name}, "redis", []string{"redis-cli", "info"}, false); strings.Join(argv, " ") != "exec "+w.Name+" redis false redis-cli info" {
		t.Fatalf("sh redis: %v", argv)
	}
	if _, err := o.ShellCommand(Target{Instance: w.Name}, "nope", nil, true); err == nil || !strings.Contains(err.Error(), "have: postgres, redis") {
		t.Fatalf("sh nope: %v", err)
	}
	if argv, _ := o.LogsCommand(Target{Instance: w.Name}, []string{"postgres"}, true); strings.Join(argv, " ") != "logs "+srv+" true postgres" {
		t.Fatalf("logs postgres: %v", argv)
	}
	if _, err := o.LogsCommand(Target{Instance: w.Name}, []string{"redis", "postgres"}, false); err == nil {
		t.Fatal("logs across an instance and a shared server")
	}

	// Destroy drops the worktree's databases and leaves main's and the templates.
	if _, err := o.Destroy(ctx, Target{Instance: w.Name}); err != nil {
		t.Fatal(err)
	}
	for db := range d.dbs[srv] {
		if strings.HasPrefix(db, "myapp_feat_x") {
			t.Fatalf("%s survived destroy", db)
		}
	}
	if len(d.dbs[srv]) != 4 {
		t.Fatalf("dbs %v", d.dbs[srv])
	}

	// With no instance left, prune drops the snapshot, its templates and the server.
	o.Destroy(ctx, Target{Instance: m.Name})
	if _, err := o.Prune(ctx, true); err != nil {
		t.Fatal(err)
	}
	reg, _ = registry.Read()
	if len(reg.Servers) != 0 || len(reg.Snapshots) != 0 || !slices.Contains(d.destroyed, srv) || len(d.dbs[srv]) != 0 {
		t.Fatalf("servers %v snapshots %v destroyed %v dbs %v", reg.Servers, reg.Snapshots, d.destroyed, d.dbs[srv])
	}

	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  redis: { isolation: shared }\n"), 0o644)
	if _, err := Resolve(main); err == nil || !strings.Contains(err.Error(), "only postgres") {
		t.Fatalf("shared redis: %v", err)
	}
}

func TestNativeOf(t *testing.T) {
	svcs, err := catalog.Resolve(map[string]string{"postgres": "", "redis": ""})
	if err != nil {
		t.Fatal(err)
	}
	got, err := nativeOf(svcs, nil, map[string]manifest.ServiceOpts{"redis": {Driver: "native"}, "postgres": {Driver: "native"}},
		map[string]manifest.ServiceOpts{"postgres": {Driver: "compose"}})
	if err != nil || len(got) != 1 || !got["redis"] {
		t.Fatalf("got %v %v", got, err)
	}
	for _, s := range svcs {
		if (s.Driver == "native") != (s.Name == "redis") {
			t.Fatalf("%s driver %q", s.Name, s.Driver)
		}
	}
	if _, err := nativeOf(svcs, map[string]bool{"postgres": true}, map[string]manifest.ServiceOpts{"postgres": {Driver: "native"}}); err == nil {
		t.Fatal("native shared postgres accepted")
	}
	if _, err := nativeOf(svcs, nil, map[string]manifest.ServiceOpts{"redis": {Driver: "podman"}}); err == nil {
		t.Fatal("unknown driver accepted")
	}
}
