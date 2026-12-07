// Package orchestrator sequences every command. It is the only place that
// decides order; each step checks current state first, so rerunning a failed
// or interrupted command finishes it.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/hooks"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/ports"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
	"github.com/mbroadhead/holt/internal/secrets"
	"github.com/mbroadhead/holt/internal/workspace"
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
	Links    []string // link_files globs, preset's then the manifest's
	Seed     manifest.Seed

	// Set when the checkout's repo is a workspace member.
	Workspace *workspace.Workspace
	Member    string
	Members   map[string]registry.Member
	Hosts     map[string]string
	Network   *driver.Network   // nil: no policy
	Policy    map[string]string // per member and service, for status

	Secrets secrets.Config // the workspace's, then the checkout's holt.yml and holt.local.yml
	Group   string         // the workspace, else the project: names the personal secret store

	ComposeFiles    []string // absolute; every member's in a workspace
	ComposeProfiles []string // profiles of those files to turn on; every member's
	WebPort         string   // a compose port key that serves the checkout's web
	Imported        []string // the services those files define
	Volumes         []string // the named volumes those files define, external ones left out

	Shared map[string]bool // services on a server the workspace or project shares
	Native map[string]bool // services the native driver runs as host processes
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
	if len(m.Processes) > 0 {
		procs := maps.Clone(preset.Processes)
		if procs == nil {
			procs = map[string]catalog.Process{}
		}
		for k, v := range m.Processes {
			procs[k] = catalog.Process{Cmd: v.Cmd}
		}
		preset.Processes = procs
	}
	if m.WebPort != "" && len(preset.Processes) > 0 {
		return Plan{}, fmt.Errorf("web_port %s: the processes would get that port as PORT too; drop web_port or the processes", m.WebPort)
	}
	links := append(slices.Clone(preset.LinkFiles), m.LinkFiles...)
	if err := gitwt.CheckPatterns(links); err != nil {
		return Plan{}, err
	}
	switch m.Seed.Strategy {
	case "", "prepare":
	case "clone":
		if _, ok := want["postgres"]; !ok {
			return Plan{}, errors.New("seed strategy clone copies postgres databases, and this checkout has no postgres service")
		}
	default:
		return Plan{}, fmt.Errorf("seed strategy %q: use prepare or clone", m.Seed.Strategy)
	}
	shared, err := sharedOf(m.Services)
	if err != nil {
		return Plan{}, err
	}
	native, err := nativeOf(svcs, shared, m.Services)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{ID: id, Project: project, Instance: id.Instance(project), Preset: preset, Services: svcs, Hooks: hookSet, Links: links, Seed: m.Seed,
		Secrets: m.Secrets, Group: project, ComposeFiles: m.ComposeFiles, ComposeProfiles: m.ComposeProfiles, WebPort: m.WebPort, Shared: shared, Native: native}
	if err := plan.Secrets.Check(); err != nil {
		return Plan{}, err
	}

	ws, member, err := workspace.For(id.CommonDir, m.Workspace)
	if err != nil {
		return Plan{}, err
	}
	if ws == nil {
		return plan, plan.importCompose(nil)
	}
	// The instance is the whole workspace for this branch: its services
	// (overriding the member's versions) and every member.
	for name, opts := range ws.Services {
		want[name] = opts.Version
	}
	if plan.Services, err = catalog.Resolve(want); err != nil {
		return Plan{}, err
	}
	if plan.Shared, err = sharedOf(m.Services, ws.Services); err != nil {
		return Plan{}, err
	}
	if plan.Native, err = nativeOf(plan.Services, plan.Shared, m.Services, ws.Services); err != nil {
		return Plan{}, err
	}
	if len(plan.Native) > 0 && ws.Network != nil {
		// shortcut: a host process is outside every policy network; gate it like a host member if needed.
		return Plan{}, fmt.Errorf("workspace %s: driver: native and a network policy do not combine yet", ws.Name)
	}
	if len(plan.Shared) > 0 && ws.Network != nil {
		// shortcut: a policy's containers reach no other compose project; route
		// the shared server through a gateway if a workspace needs both.
		return Plan{}, fmt.Errorf("workspace %s: isolation: shared and a network policy do not combine yet", ws.Name)
	}
	variant := ""
	plan.Instance = ws.Name
	if !id.Main {
		variant = gitwt.Slug(id.Branch)
		plan.Instance = ws.Name + "-" + variant
	}
	plan.Workspace, plan.Member = ws, member
	plan.Secrets, plan.Group = ws.Secrets.Merge(m.Secrets), ws.Name
	if err := plan.Secrets.Check(); err != nil {
		return Plan{}, err
	}
	plan.Members, plan.Hosts = map[string]registry.Member{}, map[string]string{}
	for name, mem := range ws.Members {
		checkout := id.Root
		if name != member {
			checkout = ws.Checkout(name, id.Branch)
		}
		rec := registry.Member{Checkout: checkout, Env: mem.Env}
		if mem.Compose != nil {
			rec.AppPort = mem.Compose.Port
		}
		plan.Members[name] = rec
		plan.Hosts[name] = ws.Host(name, variant)
		if name != member { // a member's own holt.yml names its compose files
			mm, err := manifest.Load(checkout)
			if err != nil {
				return Plan{}, fmt.Errorf("member %s: %w", name, err)
			}
			plan.ComposeFiles = append(plan.ComposeFiles, mm.ComposeFiles...)
			plan.ComposeProfiles = append(plan.ComposeProfiles, mm.ComposeProfiles...)
		}
	}
	slices.Sort(plan.ComposeFiles)
	slices.Sort(plan.ComposeProfiles)
	plan.ComposeProfiles = slices.Compact(plan.ComposeProfiles)
	if err := plan.importCompose(ws); err != nil {
		return Plan{}, err
	}
	if plan.Network, plan.Policy, err = networkOf(ws, plan.Services, plan.Imported); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// importCompose names the services of the plan's compose files, which must
// not clash with a catalog service or a member.
func (p *Plan) importCompose(ws *workspace.Workspace) error {
	if len(p.ComposeFiles) == 0 {
		return nil
	}
	names, err := manifest.ComposeServices(p.ComposeFiles)
	if err != nil {
		return err
	}
	if p.Volumes, err = manifest.ComposeVolumes(p.ComposeFiles); err != nil {
		return err
	}
	for _, v := range p.Volumes {
		// A catalog service's volume is holt-<instance>_<service> too.
		if slices.ContainsFunc(p.Services, func(s catalog.Resolved) bool { return s.Name == v }) {
			return fmt.Errorf("compose_files volume %q has the name of a catalog service; rename one", v)
		}
	}
	for _, n := range names {
		if slices.ContainsFunc(p.Services, func(s catalog.Resolved) bool { return s.Name == n }) {
			return fmt.Errorf("compose_files service %q has the name of a catalog service; rename one", n)
		}
		if _, ok := p.Members[n]; ok {
			return fmt.Errorf("compose_files service %q has the name of a member; rename one", n)
		}
		if strings.HasPrefix(n, "gw-") || strings.HasPrefix(n, "proxy-") {
			return fmt.Errorf("compose_files service %q: holt uses the gw- and proxy- prefixes", n)
		}
	}
	p.Imported = names
	return nil
}

// networkOf resolves the workspace's network policy, and says per member and
// service what it allows and whether holt enforces it: containers are
// enforced, host processes only told.
func networkOf(ws *workspace.Workspace, svcs []catalog.Resolved, imported []string) (*driver.Network, map[string]string, error) {
	if ws.Network == nil {
		return nil, nil, nil
	}
	known := map[string]bool{}
	for n := range ws.Members {
		known[n] = true
	}
	for _, s := range svcs {
		known[s.Name] = true
	}
	for _, n := range imported {
		known[n] = true
	}
	for name := range ws.Network.Egress {
		if !known[name] {
			return nil, nil, fmt.Errorf("network egress: no member or service %q", name)
		}
	}
	nw := &driver.Network{Egress: map[string]driver.Egress{}, Host: map[string]bool{}}
	if len(ws.Network.Links) > 0 {
		pairs, err := ws.Network.Pairs()
		if err != nil {
			return nil, nil, err
		}
		for _, pr := range pairs {
			for _, end := range pr {
				if !known[end] {
					return nil, nil, fmt.Errorf("network link %s -> %s: no member or service %q", pr[0], pr[1], end)
				}
			}
		}
		nw.Links = pairs
	}
	policy := map[string]string{}
	describe := func(name string, onHost bool) {
		e := ws.Network.For(name)
		nw.Egress[name] = driver.Egress{Mode: e.Mode, Allow: e.Allow}
		text := "egress " + e.Mode
		if e.Mode == "allow" {
			text = "egress " + strings.Join(e.Allow, ", ")
		}
		switch {
		case onHost && e.Mode == "allow":
			text += " (advisory: HTTP(S)_PROXY set, not enforced on the host)"
		case onHost && e.Mode == "deny":
			text += " (advisory: not enforced on the host)"
		case !onHost:
			text += " (enforced)"
		}
		policy[name] = text
	}
	for name, m := range ws.Members {
		nw.Host[name] = m.Compose == nil
		if !nw.Host[name] {
			delete(nw.Host, name)
		}
		describe(name, m.Compose == nil)
	}
	for _, s := range svcs {
		describe(s.Name, false)
	}
	for _, n := range imported {
		describe(n, false)
	}
	return nw, policy, nil
}

// Up adopts the checkout if new, allocates or re-verifies ports, starts and
// waits for services, then writes .holt/env.
func (o Orchestrator) Up(ctx context.Context, dir string) (*registry.Instance, []envgen.Var, error) {
	return o.UpFrom(ctx, dir, "")
}

// UpFrom is Up with a new instance's data from its workspace's snapshot
// named from instead of the default one.
func (o Orchestrator) UpFrom(ctx context.Context, dir, from string) (*registry.Instance, []envgen.Var, error) {
	plan, err := Resolve(dir)
	if err != nil {
		return nil, nil, err
	}
	if err := approve(plan, false); err != nil {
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

	var published map[string][]int
	if len(plan.ComposeFiles) > 0 {
		imp, ok := o.Driver.(driver.Importer)
		if !ok {
			return nil, nil, fmt.Errorf("the %s driver cannot run compose_files", o.Driver.Name())
		}
		if published, err = imp.Published(ctx, plan.ComposeFiles, plan.ComposeProfiles); err != nil {
			return nil, nil, err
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
		cur.Workspace, cur.Member, cur.Members, cur.Hosts = "", plan.Member, plan.Members, plan.Hosts
		if plan.Workspace != nil {
			cur.Workspace = plan.Workspace.Name
		}
		cur.Services = map[string]string{}
		old := cur.Ports
		cur.Ports = map[string]int{}
		taken := r.TakenPorts()
		for _, p := range old { // kept ports are taken too, so a new key never gets one
			taken[p] = true
		}
		// shortcut: the web port is never re-probed, since the app may be the one
		// holding it; re-probe once holt exec records the app's pid.
		keys := []string{"web"}
		if plan.WebPort != "" {
			keys = nil // web is that compose port, below
		}
		probe := map[string]bool{} // keys a container binds
		if plan.Workspace != nil {
			keys = nil
			for name, m := range plan.Members {
				keys = append(keys, name)
				probe[name] = m.AppPort != 0
			}
			slices.Sort(keys)
		}
		owner := map[string]string{} // port key -> the service whose port it is
		cur.Shared, cur.Drivers = nil, nil
		for svc := range plan.Native {
			if cur.Drivers == nil {
				cur.Drivers = map[string]string{}
			}
			cur.Drivers[svc] = "native"
		}
		sharedPorts := map[string]int{}
		for _, s := range plan.Services {
			cur.Services[s.Name] = s.Version
			if plan.Shared[s.Name] {
				name := serverName(plan.Group, s.Name, s.Version)
				srv := r.Servers[name]
				if srv == nil {
					p, err := ports.Next(taken)
					if err != nil {
						return err
					}
					taken[p] = true
					srv = &registry.Server{Name: name, Group: plan.Group, Service: s.Name, Version: s.Version, Port: p, Created: time.Now()}
					r.Servers[name] = srv
				}
				if cur.Shared == nil {
					cur.Shared = map[string]string{}
				}
				cur.Shared[s.Name], sharedPorts[s.Name] = name, srv.Port
				continue
			}
			keys = append(keys, s.Name)
			probe[s.Name] = true
			for _, n := range slices.Sorted(maps.Keys(s.Compose.ExtraPorts)) {
				k := catalog.ExtraKey(s.Name, n)
				keys = append(keys, k)
				probe[k], owner[k] = true, s.Name
			}
		}
		cur.Compose = published
		// The checkout's own port is keyed web, which a published port of a
		// service named web would take over; one that publishes nothing is fine.
		if plan.Workspace == nil && len(published["web"]) > 0 {
			return fmt.Errorf("compose_files service web publishes a port, and web is this checkout's own port; publish it from another service, or rename the service")
		}
		for _, svc := range slices.Sorted(maps.Keys(published)) {
			for i, t := range published[svc] {
				k := driver.PortKey(svc, i, t)
				keys = append(keys, k)
				probe[k], owner[k] = true, svc
			}
		}
		if plan.Network != nil {
			for m := range plan.Network.Host {
				if plan.Network.Egress[m].Mode == "allow" {
					keys = append(keys, driver.ProxyKey(m))
					probe[driver.ProxyKey(m)] = true
				}
			}
		}
		cur.Policy = plan.Policy
		for _, k := range keys {
			p := old[k]
			svc := k
			if owner[k] != "" {
				svc = owner[k]
			}
			if p == 0 || (probe[k] && !running[svc] && !ports.Free(p)) {
				if p, err = ports.Next(taken); err != nil {
					return err
				}
				taken[p] = true
			}
			cur.Ports[k] = p
		}
		maps.Copy(cur.Ports, sharedPorts)
		if plan.WebPort != "" && plan.Workspace == nil {
			if owner[plan.WebPort] == "" || !slices.Contains(keys, plan.WebPort) {
				return fmt.Errorf("web_port %s is no port the compose files publish", plan.WebPort)
			}
			cur.Ports["web"] = cur.Ports[plan.WebPort]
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
	// Before any hook: setup such as db:prepare may need config/master.key.
	linked, err := gitwt.LinkFiles(plan.ID.MainRoot(), plan.ID.Root, plan.Links)
	for _, rel := range linked {
		fmt.Fprintf(os.Stderr, "holt: linked %s from the main checkout\n", rel)
	}
	if err != nil {
		return nil, nil, err
	}
	// Secrets reach hooks and bootstrap steps, never .holt/env; resolved only once one runs.
	hook := lazyHook(ctx, plan, vars)
	if err := hook("before_up", inst.Root, plan.Hooks["before_up"]); err != nil {
		return nil, nil, err
	}
	apps, err := appsOf(plan, &inst)
	if err != nil {
		return nil, nil, err
	}
	// An instance whose services never came up yet starts from its workspace's snapshot.
	var restore *driver.Restore
	if inst.State == "adopted" {
		if restore, err = restoreOf(&inst, from, plan.Volumes); err != nil {
			return nil, nil, err
		}
	} else if from != "" {
		return nil, nil, fmt.Errorf("%s already has data, and --from only fills a new instance: holt destroy, then holt up --from %s", inst.Name, from)
	}
	// Shared services run on their server, restored by template copies.
	var dedicated []catalog.Resolved
	for _, s := range plan.Services {
		if inst.Shared[s.Name] == "" {
			dedicated = append(dedicated, s)
		}
	}
	var restoreShared []string
	if restore != nil {
		r := *restore
		r.Services = nil
		for _, svc := range restore.Services {
			if inst.Shared[svc] != "" {
				restoreShared = append(restoreShared, svc)
			} else {
				r.Services = append(r.Services, svc)
			}
		}
		restore = nil
		if len(r.Services) > 0 {
			restore = &r
		}
	}
	if err := o.ensureServers(ctx, &inst); err != nil {
		return nil, nil, err
	}
	if len(dedicated) > 0 || len(apps) > 0 || len(plan.ComposeFiles) > 0 {
		if err := o.Driver.Up(ctx, &inst, driver.Spec{Services: dedicated, Apps: apps, Network: plan.Network, Restore: restore, Files: plan.ComposeFiles, Profiles: plan.ComposeProfiles}); err != nil {
			return nil, nil, err
		}
	}
	if restore != nil {
		restored(restore)
	}
	if len(restoreShared) > 0 {
		reg, err := registry.Read()
		if err != nil {
			return nil, nil, err
		}
		snap, _ := SnapshotID(plan.Group, from)
		for _, svc := range restoreShared {
			if err := o.restoreShared(ctx, &inst, reg.Servers[inst.Shared[svc]], snap); err != nil {
				return nil, nil, err
			}
		}
		if restore == nil {
			restore = &driver.Restore{Name: snap} // so seed and setup treat it as restored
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
		} else {
			for _, rt := range router.InstanceRoutes(&inst) {
				if err := o.Router.Upsert(ctx, rt); err != nil {
					warn("no route for %s: %v", rt.Host, err)
				}
			}
		}
	}
	// after_create runs until it succeeds once, so a failed setup is retried by the next up.
	if !inst.SetUp && restore == nil {
		if err := o.seed(ctx, plan, &inst); err != nil {
			return nil, nil, err
		}
	}
	if err := bootstrap(plan, &inst, vars, hook); err != nil {
		return nil, nil, err
	}
	if !inst.SetUp {
		if err := hook("after_create", inst.Root, plan.Hooks["after_create"]); err != nil {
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
	return &inst, vars, hook("after_up", inst.Root, plan.Hooks["after_up"])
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
	// Before the services go, since a revoke may need them.
	if err := revoke(ctx, inst); err != nil {
		return nil, err
	}
	if err := o.dropShared(ctx, inst); err != nil {
		return nil, fmt.Errorf("dropping %s's databases on its shared server: %w", inst.Name, err)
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
	inst, err := FindAs(t)
	if err != nil {
		return nil, nil, err
	}
	sts, err := o.Driver.Status(ctx, inst)
	return inst, sts, err
}

// Env renders the env of the instance as recorded, not as holt.yml now says.
func Env(t Target) (*registry.Instance, []envgen.Var, error) {
	inst, member, err := find(t)
	if err != nil {
		return nil, nil, err
	}
	vars, err := envOf(inst, member)
	return inst, vars, err
}

// envOf is the env of one member of the instance; "" is the checkout holt up
// ran in. Another member gets its own port, host and env, and the preset its
// own checkout detects.
func envOf(inst *registry.Instance, member string) ([]envgen.Var, error) {
	svcs, err := catalog.Resolve(inst.Services)
	if err != nil {
		return nil, err
	}
	var preset catalog.Preset
	if member != "" && member != inst.Member {
		m, ok := inst.Members[member]
		if !ok {
			return nil, fmt.Errorf("%s has no member %q", inst.Name, member)
		}
		other := *inst
		other.Member = member
		if name, err := catalog.Detect(m.Checkout); err == nil && name != "" {
			preset, _ = catalog.GetPreset(name)
		}
		return envgen.Build(&other, svcs, preset)
	}
	if inst.Preset != "" {
		if preset, err = catalog.GetPreset(inst.Preset); err != nil {
			return nil, err
		}
	}
	return envgen.Build(inst, svcs, preset)
}

// Dir is the checkout a target's command runs in: its member's, else the
// instance's own.
func Dir(t Target) (string, error) {
	inst, member, err := find(t)
	if err != nil {
		return "", err
	}
	if member == "" {
		return inst.Root, nil
	}
	m, ok := inst.Members[member]
	if !ok {
		return "", fmt.Errorf("%s has no member %q", inst.Name, member)
	}
	return m.Checkout, nil
}

// Process is the command of a preset process, such as web.
func Process(dir, name string) (string, error) {
	plan, err := Resolve(dir)
	if err != nil {
		return "", err
	}
	p, ok := plan.Preset.Processes[name]
	if !ok {
		return "", fmt.Errorf("no process %q in preset %q or holt.yml's processes", name, plan.Preset.Name)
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
	vars, err := envOf(inst, "")
	if err != nil {
		return err
	}
	return lazyHook(context.Background(), plan, vars)(name, inst.Root, plan.Hooks[name])
}

// lazyHook runs hook commands with vars plus the plan's secrets, resolving
// the secrets the first time a command runs, and only then.
func lazyHook(ctx context.Context, plan Plan, vars []envgen.Var) func(name, dir string, cmds []string) error {
	var withSecrets []envgen.Var
	return func(name, dir string, cmds []string) error {
		if len(cmds) == 0 {
			return nil
		}
		if withSecrets == nil {
			sv, err := plan.SecretVars(ctx, name, vars)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			withSecrets = append(slices.Clip(vars), sv...)
		}
		return hooks.Run(name, dir, cmds, withSecrets)
	}
}

// Resolver resolves the plan's secrets.
func (p Plan) Resolver() *secrets.Resolver {
	return &secrets.Resolver{Config: p.Secrets, Group: p.Group, Instance: p.Instance, StateDir: registry.StateDir(), ConfigDir: config.Dir(), Dir: p.ID.Root}
}

// SecretVars resolves the plan's secrets as env vars, in name order; purpose
// says what asked, for the audit log. vars is the instance's env, which
// mint commands see.
func (p Plan) SecretVars(ctx context.Context, purpose string, vars []envgen.Var) ([]envgen.Var, error) {
	if len(p.Secrets.Values) == 0 {
		return nil, nil
	}
	if err := approve(p, false); err != nil {
		return nil, err
	}
	r := p.Resolver()
	r.For = purpose
	r.Vars = pairs(vars)
	m, err := r.Env(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]envgen.Var, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, envgen.Var{Key: k, Value: m[k]})
	}
	return out, nil
}

// SecretEnv resolves the secrets of the checkout at root, for a process holt
// starts; purpose names it in the audit log.
func SecretEnv(ctx context.Context, root, purpose string) ([]envgen.Var, error) {
	plan, err := Resolve(root)
	if err != nil {
		return nil, err
	}
	var vars []envgen.Var
	if inst, member, err := find(Target{Dir: root}); err == nil {
		if vars, err = envOf(inst, member); err != nil {
			return nil, err
		}
	}
	return plan.SecretVars(ctx, purpose, vars)
}

func pairs(vars []envgen.Var) []string {
	out := make([]string, 0, len(vars))
	for _, v := range vars {
		out = append(out, v.Key+"="+v.Value)
	}
	return out
}

// revoke revokes the credentials minted for inst. A checkout whose config no
// longer reads cannot say how, so its values stay in the store, with a warning.
func revoke(ctx context.Context, inst *registry.Instance) error {
	plan, err := Resolve(inst.Root)
	if err != nil {
		warn("minted secrets of %s, if any, were not revoked: %v", inst.Name, err)
		return nil
	}
	minted := false
	for _, v := range plan.Secrets.Values {
		minted = minted || v.Mint != ""
	}
	if !minted || plan.Instance != inst.Name {
		return nil
	}
	if err := approve(plan, false); err != nil {
		return err
	}
	r := plan.Resolver()
	r.For = "destroy"
	if vars, err := envOf(inst, ""); err == nil {
		r.Vars = pairs(vars)
	}
	names, err := r.Revoke(ctx)
	for _, n := range names {
		fmt.Fprintf(os.Stderr, "holt: revoked %s\n", n)
	}
	return err
}

// Target names an instance: by name when Instance is set, else the one whose
// checkout contains Dir.
type Target struct {
	Dir      string
	Instance string
	Member   string // a workspace member other than the checkout's own
}

func Find(t Target) (*registry.Instance, error) {
	inst, _, err := find(t)
	return inst, err
}

// FindAs is Find seen from the member it acts as, for what reads its own
// port and host: a copy, never written back.
func FindAs(t Target) (*registry.Instance, error) {
	inst, member, err := find(t)
	if err != nil || member == "" || member == inst.Member {
		return inst, err
	}
	if _, ok := inst.Members[member]; !ok {
		return nil, fmt.Errorf("%s has no member %q", inst.Name, member)
	}
	as := *inst
	as.Member = member
	return &as, nil
}

// find is Find, and the member to act as: t.Member, else the member whose
// checkout contains t.Dir when that is not the checkout holt up ran in.
func find(t Target) (*registry.Instance, string, error) {
	reg, err := registry.Read()
	if err != nil {
		return nil, "", err
	}
	if t.Instance != "" {
		if inst := reg.Instances[t.Instance]; inst != nil {
			return inst, t.Member, nil
		}
		return nil, "", fmt.Errorf("no instance %q: holt ls lists them", t.Instance)
	}
	id, err := gitwt.Identify(t.Dir)
	if err != nil {
		return nil, "", err
	}
	for _, inst := range reg.Instances {
		if inst.Root == id.Root {
			return inst, t.Member, nil
		}
	}
	// Another member's checkout. A main checkout stands in for members with
	// no worktree on a branch, so it can be in several instances: the main
	// instance wins, else the choice is the user's.
	var hits, mains []*registry.Instance
	var names []string
	member := map[*registry.Instance]string{}
	for _, inst := range reg.Instances {
		for name, m := range inst.Members {
			if m.Checkout == id.Root {
				hits = append(hits, inst)
				names = append(names, inst.Name)
				member[inst] = name
				if inst.Main {
					mains = append(mains, inst)
				}
				break
			}
		}
	}
	pick := func(inst *registry.Instance) (*registry.Instance, string, error) {
		if t.Member != "" {
			return inst, t.Member, nil
		}
		return inst, member[inst], nil
	}
	switch {
	case len(hits) == 1:
		return pick(hits[0])
	case len(mains) == 1:
		return pick(mains[0])
	case len(hits) > 1:
		slices.Sort(names)
		return nil, "", fmt.Errorf("%s is a member of %s: pass --instance", id.Root, strings.Join(names, ", "))
	}
	return nil, "", ErrNoInstance
}

// unroute drops the instance's route; a stopped router has none to drop.
func (o Orchestrator) unroute(ctx context.Context, inst *registry.Instance) {
	if o.Router == nil {
		return
	}
	for _, rt := range router.InstanceRoutes(inst) {
		if err := o.Router.Remove(ctx, rt.ID); err != nil {
			if !errors.Is(err, router.ErrDown) {
				warn("route for %s not removed: %v", rt.Host, err)
			}
			return
		}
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

// WorktreeNew adds a worktree for branch and brings its instance up. path
// defaults to a sibling of the main checkout: <main>-<branch slug>. base is
// where a new branch starts (default: the current checkout's HEAD).
func (o Orchestrator) WorktreeNew(ctx context.Context, dir, branch, path, base string) (string, *registry.Instance, error) {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return "", nil, err
	}
	if path == "" {
		main := id.MainRoot()
		if main == "" {
			return "", nil, errors.New("a bare repo has no main checkout to put the worktree beside: pass --path")
		}
		path = main + "-" + gitwt.Slug(branch)
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", nil, err
	}
	if _, err := os.Stat(path); err == nil {
		return "", nil, fmt.Errorf("%s already exists", path)
	}
	if base == "" {
		base = "HEAD"
	}
	if err := gitwt.AddWorktree(id.Root, path, branch, base); err != nil {
		return "", nil, err
	}
	inst, _, err := o.Up(ctx, path)
	if err != nil {
		return path, nil, fmt.Errorf("worktree %s is checked out, but its instance did not come up: %w; fix it and run holt up there", path, err)
	}
	return path, inst, nil
}

// WorktreeFind is the linked worktree named by branch or path.
func WorktreeFind(dir, name string) (gitwt.Worktree, error) {
	list, err := gitwt.Worktrees(dir)
	if err != nil {
		return gitwt.Worktree{}, err
	}
	abs, _ := filepath.Abs(name)
	if p, err := filepath.EvalSymlinks(abs); err == nil {
		abs = p
	}
	for _, wt := range list {
		if wt.Branch == name || wt.Path == abs {
			if wt.Main {
				return wt, errors.New("that is the main checkout; holt wt rm removes linked worktrees only")
			}
			return wt, nil
		}
	}
	return gitwt.Worktree{}, fmt.Errorf("no worktree for %q: holt wt ls lists them", name)
}

// WorktreeRm destroys the worktree's instance, then removes the worktree.
// Local changes stop it before anything is deleted, unless force.
func (o Orchestrator) WorktreeRm(ctx context.Context, dir string, wt gitwt.Worktree, force bool) error {
	if !force {
		dirty, err := gitwt.Dirty(wt.Path)
		if err != nil {
			return err
		}
		if dirty != "" {
			return fmt.Errorf("%s has changes or untracked files, so nothing was removed:\n%s\ncommit or discard them, or pass --force", wt.Path, dirty)
		}
	}
	if _, err := o.Destroy(ctx, Target{Dir: wt.Path}); err != nil && !errors.Is(err, ErrNoInstance) {
		return err
	}
	// The instance is gone, so its .holt dir is too; force only covers what
	// the caller already agreed to lose.
	return gitwt.RemoveWorktree(dir, wt.Path, force)
}

// seed copies databases into a new instance when its seed strategy is clone,
// before after_create, so setup such as db:prepare only migrates the copy.
// The main checkout's own instance has nothing to clone from.
func (o Orchestrator) seed(ctx context.Context, plan Plan, inst *registry.Instance) error {
	if plan.Seed.Strategy != "clone" {
		return nil
	}
	reg, err := registry.Read()
	if err != nil {
		return err
	}
	var from *registry.Instance
	if plan.Seed.From != "" {
		if from = reg.Instances[plan.Seed.From]; from == nil {
			return fmt.Errorf("seed from %q: no such instance (holt ls lists them)", plan.Seed.From)
		}
	} else {
		if inst.Main {
			return nil
		}
		for _, i := range reg.Instances {
			if i.Main && i.Workspace == inst.Workspace && (inst.Workspace != "" || i.Project == inst.Project) {
				from = i
			}
		}
		if from == nil {
			return fmt.Errorf("seed strategy clone copies the main checkout's databases, and it has no instance: run holt up in %s first, or set seed.strategy: prepare", plan.ID.MainRoot())
		}
	}
	if from.Name == inst.Name {
		return nil
	}
	if srv := inst.Shared["postgres"]; srv != "" || from.Shared["postgres"] != "" {
		if from.Shared["postgres"] != srv {
			return fmt.Errorf("seed strategy clone copies within one shared postgres server, and %s and %s are not on the same one", from.Name, inst.Name)
		}
		return o.cloneShared(ctx, from, inst, reg.Servers[srv])
	}
	if from.State != "up" {
		return fmt.Errorf("seed strategy clone needs %s up to copy from: run holt up in %s, then holt up here again", from.Name, from.Root)
	}
	c, ok := o.Driver.(driver.Cloner)
	if !ok {
		return fmt.Errorf("the %s driver cannot clone databases", o.Driver.Name())
	}
	copied, err := c.CloneDatabases(ctx, from, inst)
	for _, db := range copied {
		fmt.Fprintf(os.Stderr, "holt: cloned %s from %s\n", db, from.Name)
	}
	return err
}

// appsOf builds the compose apps of a workspace instance, their env
// rendered now that ports are known.
func appsOf(plan Plan, inst *registry.Instance) ([]driver.App, error) {
	if plan.Workspace == nil {
		return nil, nil
	}
	data := envgen.Data(inst, plan.Services)
	var apps []driver.App
	for name, m := range plan.Workspace.Members {
		if m.Compose == nil {
			continue
		}
		v := data
		v.Port = inst.Ports[name]
		env, err := envgen.Render("member "+name, m.Compose.Env, v)
		if err != nil {
			return nil, err
		}
		apps = append(apps, driver.App{
			Name:       name,
			Context:    filepath.Join(plan.Members[name].Checkout, m.Compose.Build),
			Dockerfile: m.Compose.Dockerfile,
			Port:       m.Compose.Port,
			Env:        env,
		})
	}
	slices.SortFunc(apps, func(a, b driver.App) int { return strings.Compare(a.Name, b.Name) })
	return apps, nil
}

// bootstrap runs the workspace's steps in order, in each step's member
// checkout with this checkout's env. A step marked once is recorded when it
// succeeds; done_when exiting 0 skips a step.
// bootstrap runs the workspace's steps through hook, which adds secrets;
// done_when checks get vars alone, so a skipped step resolves none.
func bootstrap(plan Plan, inst *registry.Instance, vars []envgen.Var, hook func(name, dir string, cmds []string) error) error {
	if plan.Workspace == nil {
		return nil
	}
	for _, step := range plan.Workspace.Bootstrap {
		if step.Once && inst.Done[step.Name] {
			continue
		}
		dir := inst.Root
		if step.In != "" {
			dir = inst.Members[step.In].Checkout
		}
		if step.DoneWhen != "" && hooks.Check(dir, step.DoneWhen, vars) {
			continue
		}
		if err := hook("bootstrap "+step.Name, dir, []string{step.Run}); err != nil {
			return err
		}
		if step.Once {
			if err := registry.Update(func(r *registry.Registry) error {
				if cur := r.Instances[inst.Name]; cur != nil {
					if cur.Done == nil {
						cur.Done = map[string]bool{}
					}
					cur.Done[step.Name] = true
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
