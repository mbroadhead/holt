// Package orchestrator sequences every command. It is the only place that
// decides order; each step checks current state first, so rerunning a failed
// or interrupted command finishes it.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/dataset"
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
	// Subdomains: the port keys (a member's, or web) set web_subdomains.
	Subdomains map[string]bool
	Network    *driver.Network   // nil: no policy
	Policy     map[string]string // per member and service, for status

	Secrets secrets.Config // the workspace's, then the checkout's holt.yml and holt.local.yml
	Group   string         // the workspace, else the project: names the personal secret store
	// Deliver is the secrets each container gets, by its name in the
	// instance: a member's compose: app, or <component>--<service>.
	Deliver map[string]Delivery

	ComposeFiles    []string                       // absolute; every member's in a workspace, and the workspace file's
	ComposeSets     [][]string                     // ComposeFiles by source: each member's, then the workspace's, each loaded on its own
	ComposeEnv      map[string]string              // what compose files interpolate: HOLT_CHECKOUT_<MEMBER>, HOLT_WORKSPACE_DIR
	ComposeProfiles []string                       // profiles of those files to turn on; every member's
	WebPort         string                         // a compose port key that serves the checkout's web
	Routes          map[string]manifest.RoutePorts // services serving HTTP -> their container ports, each routed by name
	Imported        []string                       // the services those files define
	Also            []string                       // grants to ask for beyond its own: holt approve's, of components off
	Volumes         []string                       // the named volumes those files define, external ones left out

	Shared map[string]bool // services on a server the workspace or project shares
	Native map[string]bool // services the native driver runs as host processes

	Env         map[string]string              // holt.yml's env templates, recorded for a single checkout
	Label       string                         // a workspace instance's name after "<workspace>-"
	MemberHooks map[string]map[string][]string // each workspace member's hooks
	MemberLinks map[string][]string            // each workspace member's link_files
	MemberWeb   map[string]string              // each workspace member's web_port, where it sets one
	Conflict    string                         // why holt up cannot bind the member it runs in

	// Set for a scenario.
	MemberCompose map[string]ComposeSet                  // each component's own compose files
	Provides      map[string]map[string]manifest.Provide // each component's outputs
	Needs         map[string]map[string]manifest.Need    // each component's inputs
	Processes     map[string]map[string]catalog.Process  // each component's host processes
	Scripts       map[string]map[string]string           // each member's scripts; "": a single checkout's
	Expose        map[string][]int                       // container ports outputs need published, by <component>--<service>
	Wires         []registry.Wire
	Off           []string             // components left off: start: manual ones not asked for
	Whole         *workspace.Workspace // the scenario file with every component, on or off: for what spans them all, as rotate
	DatasetKeys   map[string]bool      // secrets only datasets decrypt with: never a container's or a process's
}

// selection is which components of a scenario holt up turns on: the ones
// named (holt up --only), else the start: auto ones, and in either case the
// ones already running, unless exact (holt down --only: these and no more).
type selection struct {
	only  []string
	exact bool
	still bool // leave the worktrees of ref bindings where they are: nothing starts from them
	all   bool // every component, on or off
	ran   bool // every component that ever ran in the instance, for what they left to clean up
	named bool // the instance was named, not found from where holt runs: its record says where members run
	held  bool // fail rather than make a ref binding's worktree
}

// ComposeSet is one component's compose files, and the secrets their
// containers get.
type ComposeSet struct {
	Files, Profiles []string
	Secrets         []string
	SecretsEnv      bool
}

// used is the compose profiles holt use picked for the instance, else the
// config's.
func used(instance string, config []string) []string {
	if reg, err := registry.Read(); err == nil {
		if inst := reg.Instances[instance]; inst != nil && inst.Use != nil {
			return inst.Use
		}
	}
	return config
}

// Use records the compose profiles an instance runs with in place of its
// config's; none returns it to the config's. holt up then applies them.
func Use(t Target, profiles []string) (*registry.Instance, error) {
	inst, err := Find(t)
	if err != nil {
		return nil, err
	}
	if inst.Scoped {
		// shortcut: a scenario turns profiles on per component; pick them there until a scenario needs this.
		return nil, fmt.Errorf("%s is a scenario's instance; holt use works on a workspace's or a project's", inst.Name)
	}
	slices.Sort(profiles)
	profiles = slices.Compact(profiles)
	return inst, registry.Update(func(r *registry.Registry) error {
		if cur := r.Instances[inst.Name]; cur != nil {
			cur.Use = profiles
		}
		return nil
	})
}

func Resolve(dir string) (Plan, error) { return resolve(dir, "", false, "", false, selection{}) }

// ResolveFor is Resolve for a command's target: the plan of the instance it
// names, else of its checkout.
func ResolveFor(t Target) (Plan, error) {
	if t.Instance == "" {
		return Resolve(t.Dir)
	}
	inst, err := Find(t)
	if err != nil {
		return Plan{}, err
	}
	return ResolveInstance(inst)
}

// ResolveNamed is Resolve in the workspace or scenario of that name, for a
// repo in several, before any instance of it exists.
func ResolveNamed(dir, name string) (Plan, error) {
	return resolve(dir, "", false, name, false, selection{})
}

// workspaceFor is workspace.For, and for a repo in several workspaces with
// none named, the one of the instance the checkout's .holt/env focuses: the
// one holt up <name> last brought up there.
func workspaceFor(id gitwt.Identity, name string) (*workspace.Workspace, []string, error) {
	ws, members, err := workspace.For(id.CommonDir, name)
	if name != "" || !errors.Is(err, workspace.ErrSeveral) {
		return ws, members, err
	}
	reg, rerr := registry.Read()
	if rerr != nil {
		return nil, nil, err
	}
	inst := reg.Instances[envgen.Focused(id.Root)]
	if inst == nil || inst.Workspace == "" {
		return nil, nil, err
	}
	return workspace.For(id.CommonDir, inst.Workspace)
}

// ResolveInstance is the plan of a recorded instance: from its own checkout
// and, in a workspace, its own label ("" for the main one), wherever the
// command runs.
func ResolveInstance(inst *registry.Instance) (Plan, error) {
	return resolve(inst.Root, inst.Label, inst.Workspace != "", inst.Workspace, false, selection{named: true})
}

// ResolveAs is Resolve for a workspace instance with a label of its own
// ("" names the branch's instance). A workspace plan reads nothing
// instance-wide from the checkout it starts in: the project is the
// workspace, the services are every member's, and an instance that exists
// keeps the checkouts its members are bound to.
func ResolveAs(dir, label string) (Plan, error) {
	return resolve(dir, label, label != "", "", false, selection{})
}

// resolve is ResolveAs; labeled says label is the instance's, even "" (the
// main one), rather than left to the checkout's branch. scenario names the
// workspace or scenario when the repo is in several. up says holt up asks:
// only then does a ref binding's worktree move to the ref as it is now.
func resolve(dir, label string, labeled bool, scenario string, up bool, sel selection) (Plan, error) {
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
		if project, err = defaultProject(id); err != nil {
			return Plan{}, err
		}
	}
	ws, members, err := workspaceFor(id, or(scenario, m.Workspace))
	if err != nil {
		return Plan{}, err
	}
	if ws == nil && len(m.Components) > 0 {
		// Outside a scenario, a repo of several components runs one.
		if m, _, err = m.Component("", project); err != nil {
			return Plan{}, err
		}
	}
	if ws != nil && len(members) == 1 && len(m.Components) == 0 {
		m = overlay(m, ws.Members[members[0]]) // before the preset is picked: preset: none there brings no services
	}
	// Merge order, last wins: preset, then holt.yml and holt.local.yml.
	preset, err := presetOf(id.Root, m)
	if err != nil {
		return Plan{}, err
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
	hookSet, err := hooksOf(preset, m)
	if err != nil {
		return Plan{}, err
	}
	if m.WebPort != "" && len(preset.Processes) > 0 {
		return Plan{}, fmt.Errorf("web_port %s: the processes would get that port as PORT too; drop web_port or the processes", m.WebPort)
	}
	links, err := linksOf(preset, m)
	if err != nil {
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
		Secrets: m.Secrets, Group: project, ComposeFiles: m.ComposeFiles, ComposeProfiles: m.ComposeProfiles, WebPort: m.WebPort, Shared: shared, Native: native,
		Env: m.Env, Subdomains: map[string]bool{}, Routes: m.Routes, Scripts: map[string]map[string]string{"": m.Scripts}}
	if m.WebSubdomains {
		plan.Subdomains["web"] = true
	}
	if len(m.ComposeFiles) > 0 {
		plan.ComposeSets = [][]string{m.ComposeFiles}
	}
	if err := plan.Secrets.Check(); err != nil {
		return Plan{}, err
	}

	if len(sel.only) > 0 && (ws == nil || !ws.Scoped) {
		return Plan{}, fmt.Errorf("--only picks components of a scenario, and %s runs in none", id.Root)
	}
	if ws == nil {
		if m.SecretsEnv {
			return Plan{}, errSecretsEnv("")
		}
		if label != "" && labeled {
			return Plan{}, fmt.Errorf("a label names one of several instances of a workspace, and %s is in none", id.Root)
		}
		plan.ComposeProfiles = used(plan.Instance, plan.ComposeProfiles)
		return plan, plan.importCompose(nil)
	}
	// The instance is the whole workspace for this branch, or for the label.
	variant := gitwt.Slug(label)
	if !labeled && !id.Main {
		variant = gitwt.Slug(id.Branch)
	}
	plan.Instance, plan.Label, plan.Project = ws.Name, variant, ws.Name
	if variant != "" {
		plan.Instance = ws.Name + "-" + variant
	}
	var cur *registry.Instance
	if reg, err := registry.Read(); err == nil {
		if c := reg.Instances[plan.Instance]; c != nil && c.Workspace == ws.Name {
			cur = c
		}
	}
	noEntry := false                    // no component of the checkout holt runs in is on
	plan.DatasetKeys = ws.DatasetKeys() // of every dataset, so a key stays holt's while its component is off
	if ws.Scoped {
		on, err := componentsOn(ws, cur, up, sel)
		if err != nil {
			return Plan{}, err
		}
		for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
			if !on[name] {
				plan.Off = append(plan.Off, name)
			}
		}
		mine := members
		members = slices.DeleteFunc(slices.Clone(members), func(n string) bool { return !on[n] })
		if len(members) == 0 {
			if len(sel.only) == 0 {
				return Plan{}, fmt.Errorf("%s runs as %s of scenario %s, which is off (start: manual): holt up --only %s",
					id.Root, plural("component", mine), ws.Name, strings.Join(mine, ","))
			}
			// Components named from another member's checkout: none runs from this
			// one, so the first of them stands for the checkout holt up ran in.
			members = []string{slices.Sorted(maps.Keys(on))[0]}
			noEntry = true
		}
		plan.Whole = ws
		ws = ws.Only(on)
	}
	entry := map[string]bool{}
	for _, name := range members {
		// Holt's own worktree at a ref is no checkout of the user's to run from.
		entry[name] = !noEntry && !isRefPath(id.Root, plan.Instance, name)
		if sel.named && cur != nil {
			if rec, ok := cur.Members[name]; ok {
				entry[name] = entry[name] && rec.Checkout == id.Root && rec.Image == "" && !rec.Owned
			} else if mem := ws.Members[name]; mem.Ref != "" || mem.Image != "" {
				entry[name] = false
			}
		}
	}
	plan.Workspace, plan.Member, plan.Group = ws, members[0], ws.Name

	// Every member's services, presets, hooks, links and secrets, read from
	// the checkout it is bound to, in name order.
	want = map[string]string{}
	setBy := map[string]string{}
	var layers []map[string]manifest.ServiceOpts
	plan.Secrets = ws.Secrets
	plan.Secrets.Layers = map[string]map[string]secrets.BackendConfig{"": ws.Secrets.Backends}
	defs := secretDefs{ws: ws.Secrets.Backends}
	if err := defs.add("the workspace file", "", ws.Secrets); err != nil {
		return Plan{}, err
	}
	plan.Members, plan.Hosts, plan.Subdomains = map[string]registry.Member{}, map[string]string{}, map[string]bool{}
	plan.MemberHooks, plan.MemberLinks = map[string]map[string][]string{}, map[string][]string{}
	plan.MemberWeb = map[string]string{}
	plan.ComposeFiles, plan.ComposeSets, plan.ComposeProfiles = nil, nil, nil
	plan.ComposeEnv = map[string]string{}
	plan.MemberCompose, plan.Provides, plan.Needs = map[string]ComposeSet{}, map[string]map[string]manifest.Provide{}, map[string]map[string]manifest.Need{}
	plan.Processes = map[string]map[string]catalog.Process{}
	plan.Routes = maps.Clone(ws.Routes)
	plan.Scripts = map[string]map[string]string{"": m.Scripts} // its own still, for an instance from before the workspace
	for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
		mem := ws.Members[name]
		b, err := defaultBinding(ws, plan.Instance, name, id, entry[name])
		if err != nil {
			return Plan{}, err
		}
		def := b.Checkout
		if cur != nil {
			var conflict bool
			b.Checkout, b.Pinned, conflict = boundCheckout(cur, name, mem.Path, b.Checkout, entry[name])
			// A recorded binding elsewhere, or one holt bind pinned (even to the
			// default checkout, as an image member's main checkout is), keeps
			// what it was; the default one takes the scenario's ref or image as it is now.
			if rec := cur.Members[name]; rec.Checkout == b.Checkout && (b.Checkout != def || rec.Pinned) {
				b.Owned, b.Image, b.Ref = rec.Owned, rec.Image, rec.Ref
			}
			if conflict {
				plan.Conflict = fmt.Sprintf("member %s of %s runs from %s; holt bind %s=%s --instance %s moves it here",
					name, cur.Name, cur.Members[name].Checkout, name, id.Root, cur.Name)
			}
		}
		// The ref's worktree only when the member runs from it: one bound elsewhere, or pinned, gets none.
		if mem.Ref != "" && !entry[name] && b.Checkout == def && !b.Pinned {
			if _, err := os.Stat(b.Checkout); err != nil && sel.held {
				if b.Checkout = refElsewhere(ws.Name, name, mem.Ref); b.Checkout == "" {
					return Plan{}, fmt.Errorf("member %s: %w", name, err)
				}
			} else if _, err := RefCheckout(plan.Instance, name, mem.Path, mem.Ref, up && !sel.still); err != nil {
				return Plan{}, err
			}
		}
		checkout, pinned := b.Checkout, b.Pinned
		base := m
		if !entry[name] {
			if base, err = manifest.Load(checkout); err != nil {
				return Plan{}, fmt.Errorf("member %s: %w", name, err)
			}
		}
		mm, component, err := base.Component(mem.Component, mem.Implicit(name))
		if err != nil {
			return Plan{}, fmt.Errorf("member %s: %w", name, err)
		}
		// A scenario may bring a component's compose files and outputs itself.
		if len(mem.ComposeFiles) > 0 {
			if len(mm.ComposeFiles) > 0 {
				return Plan{}, fmt.Errorf("component %s: the scenario's compose_files and its repo's holt.yml both bring compose files; keep one", name)
			}
			mm.ComposeFiles = mem.ComposeFiles
		}
		if len(mem.Provides) > 0 {
			merged := maps.Clone(mem.Provides)
			for out, pr := range mm.Provides {
				if _, clash := merged[out]; clash {
					return Plan{}, fmt.Errorf("component %s: output %s is in both the scenario's provides and its repo's holt.yml; keep one", name, out)
				}
				merged[out] = pr
			}
			mm.Provides = merged
		}
		mm = overlay(mm, mem)
		mp, err := presetOf(checkout, mm)
		if err != nil {
			return Plan{}, fmt.Errorf("member %s: %w", name, err)
		}
		plan.Provides[name], plan.Needs[name], plan.Processes[name], plan.Scripts[name] = mm.Provides, mm.Needs, mp.Processes, mm.Scripts
		if plan.MemberHooks[name], err = hooksOf(mp, mm); err != nil {
			return Plan{}, fmt.Errorf("member %s: %w", name, err)
		}
		if plan.MemberLinks[name], err = linksOf(mp, mm); err != nil {
			return Plan{}, fmt.Errorf("member %s: %w", name, err)
		}
		for _, svc := range mp.Services {
			if _, ok := want[svc]; !ok {
				want[svc] = ""
			}
		}
		for svc, opts := range mm.Services {
			if v := want[svc]; v != "" && opts.Version != "" && v != opts.Version && ws.Services[svc].Version == "" {
				return Plan{}, fmt.Errorf("workspace %s: members %s and %s ask for %s %s and %s; set its version in the workspace's services", ws.Name, setBy[svc], name, svc, v, opts.Version)
			}
			if opts.Version != "" || want[svc] == "" {
				want[svc], setBy[svc] = opts.Version, name
			}
		}
		layers = append(layers, mm.Services)
		// Its values read through its own backends, whatever another
		// member names a backend of its own.
		layer := mm.Secrets.InLayer(name)
		if err := defs.add("member "+name, name, layer); err != nil {
			return Plan{}, err
		}
		plan.Secrets = plan.Secrets.Merge(layer)
		// Its containers get its own secrets and the workspace's.
		own := slices.DeleteFunc(slices.Sorted(maps.Keys(ws.Secrets.Merge(mm.Secrets).Values)), func(n string) bool { return plan.DatasetKeys[n] })
		switch {
		case mem.Compose != nil:
			plan.deliverTo(name, own, mm.SecretsEnv)
		case ws.Scoped && len(mm.ComposeFiles) > 0: // per service, once importScoped names them
		case mm.SecretsEnv:
			return Plan{}, errSecretsEnv("member " + name + ": ")
		}
		if len(mm.Routes) > 0 && ws.Scoped {
			return Plan{}, fmt.Errorf("component %s: routes: in a scenario component's holt.yml are not supported; route it with provides: { http: ... }", name)
		}
		for svc, ports := range mm.Routes {
			if have, ok := plan.Routes[svc]; ok && !slices.Equal(have, ports) {
				return Plan{}, fmt.Errorf("member %s: routes: %s is %v in its holt.yml and %v elsewhere in the workspace; keep one", name, svc, ports, have)
			}
			if plan.Routes == nil {
				plan.Routes = map[string]manifest.RoutePorts{}
			}
			plan.Routes[svc] = ports
		}
		if ws.Scoped {
			if mm.WebPort != "" {
				return Plan{}, fmt.Errorf("member %s: web_port %s does not route a scenario component; use provides: { http: { service: ..., port: ... } }", name, mm.WebPort)
			}
			plan.MemberCompose[name] = ComposeSet{Files: mm.ComposeFiles, Profiles: mm.ComposeProfiles, Secrets: own, SecretsEnv: mm.SecretsEnv}
		} else {
			plan.ComposeFiles = append(plan.ComposeFiles, mm.ComposeFiles...)
			if len(mm.ComposeFiles) > 0 {
				plan.ComposeSets = append(plan.ComposeSets, mm.ComposeFiles)
			}
			plan.ComposeProfiles = append(plan.ComposeProfiles, mm.ComposeProfiles...)
			if web := or(mem.WebPort, mm.WebPort); web != "" {
				if len(mp.Processes) > 0 {
					return Plan{}, fmt.Errorf("member %s: web_port %s: the processes would get that port as PORT too; drop web_port or the processes", name, web)
				}
				plan.MemberWeb[name] = web
			}
		}
		rec := registry.Member{Checkout: checkout, Pinned: pinned, Env: mem.Env, Preset: or(mp.Name, "none"), ManifestEnv: mm.Env,
			Component: component, Owned: b.Owned, Image: b.Image, Ref: b.Ref}
		if mem.Compose != nil {
			rec.AppPort = mem.Compose.Port
		}
		plan.Members[name] = rec
		plan.Hosts[name] = ws.Host(name, variant)
		if mem.WebSubdomains || mm.WebSubdomains {
			plan.Subdomains[name] = true
		}
		plan.ComposeEnv[CheckoutVar(name)] = checkout
	}
	if len(ws.ComposeFiles) > 0 {
		plan.ComposeFiles = append(plan.ComposeFiles, ws.ComposeFiles...)
		plan.ComposeSets = append(plan.ComposeSets, ws.ComposeFiles)
	}
	if ws.File != "" {
		plan.ComposeEnv["HOLT_WORKSPACE_DIR"] = filepath.Dir(ws.File)
	}
	for name, opts := range ws.Services {
		if _, ok := want[name]; !ok || opts.Version != "" {
			want[name] = opts.Version
		}
	}
	if plan.Services, err = catalog.Resolve(want); err != nil {
		return Plan{}, err
	}
	layers = append(layers, ws.Services)
	if plan.Shared, err = sharedOf(layers...); err != nil {
		return Plan{}, err
	}
	if plan.Native, err = nativeOf(plan.Services, plan.Shared, layers...); err != nil {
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
	if err := plan.Secrets.Check(); err != nil {
		return Plan{}, err
	}
	slices.Sort(plan.ComposeFiles)
	plan.ComposeProfiles = append(plan.ComposeProfiles, ws.ComposeProfiles...)
	slices.Sort(plan.ComposeProfiles)
	plan.ComposeProfiles = used(plan.Instance, slices.Compact(plan.ComposeProfiles))
	if ws.Scoped {
		if err := plan.importScoped(); err != nil {
			return Plan{}, err
		}
		if plan.Wires, err = plan.wires(); err != nil {
			return Plan{}, err
		}
	} else if err := plan.importCompose(ws); err != nil {
		return Plan{}, err
	}
	if ws.Scoped {
		plan.Network, plan.Policy, err = plan.scopedNetwork()
	} else {
		plan.Network, plan.Policy, err = networkOf(ws, plan.Services, plan.Imported)
	}
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// componentsOn is which components of scenario ws run; see selection. Off
// holt up, they are the ones the instance runs, else the start: auto ones.
func componentsOn(ws *workspace.Workspace, cur *registry.Instance, up bool, sel selection) (map[string]bool, error) {
	on := map[string]bool{}
	for name := range ws.Members {
		if sel.all || sel.ran && cur != nil && (cur.Members[name].Checkout != "" || slices.Contains(cur.Ran, name)) {
			on[name] = true
		}
	}
	if len(on) > 0 {
		return on, nil
	}
	for _, name := range sel.only {
		if _, ok := ws.Members[name]; !ok {
			if sel.exact { // named by the record, and since gone from the scenario
				continue
			}
			return nil, fmt.Errorf("--only %s: scenario %s has components %s", name, ws.Name, strings.Join(slices.Sorted(maps.Keys(ws.Members)), ", "))
		}
		on[name] = true
	}
	if sel.exact {
		if len(on) == 0 {
			return nil, fmt.Errorf("scenario %s no longer has %s", ws.Name, plural("component", sel.only))
		}
		return on, nil
	}
	if cur != nil && (!up || cur.State == "up") {
		for name := range cur.Members {
			if _, ok := ws.Members[name]; ok {
				on[name] = true
			}
		}
		if !up && len(on) > 0 {
			return on, nil
		}
	}
	if len(sel.only) == 0 {
		for name, m := range ws.Members {
			if !m.Manual {
				on[name] = true
			}
		}
	}
	if len(on) == 0 && !up {
		// Nothing runs and nothing starts by default: a command other than up
		// (holt dataset, holt ws) still reads the scenario as a whole.
		for name := range ws.Members {
			on[name] = true
		}
	}
	if len(on) == 0 {
		return nil, fmt.Errorf("every component of scenario %s is start: manual: holt up --only <component>, of %s", ws.Name, strings.Join(slices.Sorted(maps.Keys(ws.Members)), ", "))
	}
	return on, nil
}

func plural(word string, names []string) string {
	if len(names) == 1 {
		return word + " " + names[0]
	}
	return word + "s " + strings.Join(names, ", ")
}

// boundCheckout is where a member of an existing workspace instance runs.
// A recorded binding stays, except a default one to the member's main
// checkout, which a worktree on the branch replaces, and one whose checkout
// is gone. def is where the member would run in a new instance; for the
// member holt runs in (entry), that is its checkout, and a binding elsewhere
// that would stay is a conflict for holt up to report.
func boundCheckout(cur *registry.Instance, name, main, def string, entry bool) (checkout string, pinned, conflict bool) {
	rec, ok := cur.Members[name]
	if !ok || rec.Checkout == "" {
		return def, false, false
	}
	if rec.Checkout == def {
		return def, rec.Pinned, false
	}
	if _, err := os.Stat(rec.Checkout); err != nil {
		return def, false, false
	}
	// The workspace file now names another repo for the member, as holt edit
	// and holt run write it: a binding to the old repo is no binding of this one.
	if was, err := gitwt.Identify(rec.Checkout); err == nil {
		if now, err := gitwt.Identify(main); err == nil && was.CommonDir != now.CommonDir {
			return def, false, false
		}
	}
	keep := rec.Pinned || rec.Checkout != main
	if entry {
		return def, false, keep
	}
	if keep {
		return rec.Checkout, rec.Pinned, false
	}
	return def, false, false
}

// presetOf is the preset a checkout runs with: holt.yml's, else the one its
// files detect, with holt.yml's processes and env over it.
func presetOf(root string, m manifest.Manifest) (catalog.Preset, error) {
	name := m.Preset
	if name == "" {
		var err error
		if name, err = catalog.Detect(root); err != nil {
			return catalog.Preset{}, err
		}
	}
	preset, err := presetNamed(name, m.Env)
	if err != nil {
		return catalog.Preset{}, err
	}
	if len(m.Processes) > 0 {
		procs := maps.Clone(preset.Processes)
		if procs == nil {
			procs = map[string]catalog.Process{}
		}
		for k, v := range m.Processes {
			procs[k] = catalog.Process{Cmd: v.Cmd, Scope: v.Scope}
		}
		preset.Processes = procs
	}
	return preset, nil
}

// overlay is a member's manifest with what its workspace file says over it,
// for a repo that carries no holt.yml: the preset, processes by name, and
// link_files added to the repo's own.
func overlay(m manifest.Manifest, mem workspace.Member) manifest.Manifest {
	if mem.Preset != "" {
		m.Preset = mem.Preset
	}
	if len(mem.Processes) > 0 {
		procs := map[string]manifest.Process{}
		maps.Copy(procs, m.Processes)
		maps.Copy(procs, mem.Processes)
		m.Processes = procs
	}
	if len(mem.Scripts) > 0 {
		scripts := maps.Clone(m.Scripts)
		if scripts == nil {
			scripts = map[string]string{}
		}
		maps.Copy(scripts, mem.Scripts)
		m.Scripts = scripts
	}
	for _, l := range mem.LinkFiles {
		if !slices.Contains(m.LinkFiles, l) {
			m.LinkFiles = append(slices.Clip(m.LinkFiles), l)
		}
	}
	return m
}

// presetNamed is a catalog preset ("" or "none": none) with env over its own.
func presetNamed(name string, env map[string]string) (catalog.Preset, error) {
	var preset catalog.Preset
	if name != "" && name != "none" {
		var err error
		if preset, err = catalog.GetPreset(name); err != nil {
			return catalog.Preset{}, err
		}
	}
	if len(env) > 0 {
		merged := maps.Clone(preset.Env)
		if merged == nil {
			merged = map[string]string{}
		}
		maps.Copy(merged, env)
		preset.Env = merged
	}
	return preset, nil
}

// hooksOf is a checkout's hooks: holt.yml's list per hook over the preset's.
func hooksOf(preset catalog.Preset, m manifest.Manifest) (map[string][]string, error) {
	out := map[string][]string{}
	for _, src := range []map[string][]string{preset.Hooks, m.Hooks} {
		for k, v := range src {
			if !slices.Contains(catalog.HookNames, k) {
				return nil, fmt.Errorf("unknown hook %q (have: %v)", k, catalog.HookNames)
			}
			out[k] = v
		}
	}
	return out, nil
}

// linksOf is a checkout's link_files globs, the preset's then holt.yml's.
func linksOf(preset catalog.Preset, m manifest.Manifest) ([]string, error) {
	links := append(slices.Clone(preset.LinkFiles), m.LinkFiles...)
	return links, gitwt.CheckPatterns(links)
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// CheckoutVar is the variable compose files read a member's checkout from.
func CheckoutVar(member string) string { return workspace.CheckoutVar(member) }

var checkoutRef = regexp.MustCompile(`\$\{?(HOLT_CHECKOUT_[A-Za-z0-9_]+)`)

// checkCheckoutRefs refuses a compose file that reads a member's checkout
// holt does not set: docker compose would put an empty string there, and a
// bind mount of "" or a build of the wrong folder fails far from its cause.
func (p *Plan) checkCheckoutRefs() error {
	for _, f := range p.ComposeFiles {
		data, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("compose_files: %w", err)
		}
		for _, m := range checkoutRef.FindAllSubmatch(data, -1) {
			if v := string(m[1]); p.ComposeEnv[v] == "" {
				return fmt.Errorf("compose_files %s reads %s, which names no member of this workspace", f, v)
			}
		}
	}
	return nil
}

// importCompose names the services of the plan's compose files, which must
// not clash with a catalog service or a member.
func (p *Plan) importCompose(ws *workspace.Workspace) error {
	if len(p.ComposeFiles) == 0 {
		return nil
	}
	if err := p.checkCheckoutRefs(); err != nil {
		return err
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
		if strings.HasPrefix(n, "gw-") || strings.HasPrefix(n, "proxy-") || strings.HasPrefix(n, "holt-") {
			return fmt.Errorf("compose_files service %q: holt uses the gw-, proxy- and holt- prefixes", n)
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
	if err := networkExtras(ws.Network, nw, func(n string) bool { return known[n] }, policy); err != nil {
		return nil, nil, err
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
	return o.UpWith(ctx, dir, UpOptions{From: from})
}

// UpOptions are holt up's choices beyond the checkout it runs in.
type UpOptions struct {
	From     string // a new instance's data from this snapshot
	Label    string // a workspace instance of this label instead of the branch's
	Instance string // this recorded instance, from its own checkout and label
	Scenario string // this scenario's instance, whatever repo dir is in
	Capture  bool   // capture this run (refuse), whatever the config says
	// Only turns on these components of a scenario as well as the ones
	// running, in place of its start: auto ones; with Exact, these alone.
	Only  []string
	Exact bool
	// Prune, with Exact, only takes away what Only leaves out: it rewrites
	// the instance's files and removes those containers, and starts, runs and
	// loads nothing (holt down --only).
	Prune bool
	// Config, when set, gets the compose file holt up would run, and up stops
	// there: ports are allocated and recorded, and nothing starts, links or runs.
	Config *[]byte
}

// UpWith is Up with options.
func (o Orchestrator) UpWith(ctx context.Context, dir string, opts UpOptions) (*registry.Instance, []envgen.Var, error) {
	from := opts.From
	if opts.Instance != "" {
		reg, err := registry.Read()
		if err != nil {
			return nil, nil, err
		}
		inst := reg.Instances[opts.Instance]
		if inst == nil {
			return nil, nil, fmt.Errorf("no instance %q: holt ls lists them", opts.Instance)
		}
		dir, opts.Label, opts.Scenario = inst.Root, inst.Label, inst.Workspace
		if opts.Prune {
			opts.Capture = inst.Capture // what keeps running is captured as it was
		}
	}
	if err := approveTrust(dir, opts.Scenario); err != nil {
		return nil, nil, err
	}
	plan, err := resolve(dir, opts.Label, opts.Label != "" || opts.Instance != "", opts.Scenario, true, selection{only: opts.Only, exact: opts.Exact, named: opts.Instance != "", still: opts.Prune || opts.Config != nil})
	if err != nil {
		return nil, nil, err
	}
	if plan.Conflict != "" {
		return nil, nil, errors.New(plan.Conflict)
	}
	if err := approve(plan, false); err != nil {
		return nil, nil, err
	}
	if opts.Capture {
		// After approve: capture only narrows, and the config's grants stay recorded as they are.
		if err := plan.captureRun(); err != nil {
			return nil, nil, err
		}
	}
	// Ports of services already running are ours; only stopped ones are probed.
	running := map[string]bool{}
	if reg, err := registry.Read(); err == nil {
		if inst := reg.Instances[plan.Instance]; inst != nil && (inst.Root == plan.ID.Root || plan.Workspace != nil && inst.Workspace == plan.Workspace.Name) {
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
	if len(plan.MemberCompose) > 0 {
		imp, ok := o.Driver.(driver.Importer)
		if !ok {
			return nil, nil, fmt.Errorf("the %s driver cannot run compose files", o.Driver.Name())
		}
		if published, err = plan.scopedPublished(ctx, imp); err != nil {
			return nil, nil, err
		}
	} else if len(plan.ComposeFiles) > 0 {
		imp, ok := o.Driver.(driver.Importer)
		if !ok {
			return nil, nil, fmt.Errorf("the %s driver cannot run compose_files", o.Driver.Name())
		}
		if published, err = imp.Published(ctx, plan.ComposeSets, plan.ComposeProfiles, plan.ComposeEnv); err != nil {
			return nil, nil, err
		}
	}

	var inst registry.Instance
	var prev *registry.Instance // as recorded before, if it was
	var gone []string           // components on before and off now: their routes go
	goneAt := map[string]bool{} // and the checkouts they ran from
	err = registry.Update(func(r *registry.Registry) error {
		cur := r.Instances[plan.Instance]
		if cur == nil {
			cur = &registry.Instance{Name: plan.Instance, State: "adopted", Created: time.Now()}
			r.Instances[plan.Instance] = cur
		} else if plan.Workspace == nil && cur.Root != plan.ID.Root {
			return fmt.Errorf("instance %s already belongs to %s; set a different project: in holt.local.yml", plan.Instance, cur.Root)
		} else if plan.Workspace != nil && cur.Workspace != plan.Workspace.Name {
			return fmt.Errorf("instance %s belongs to %s, not to workspace %s", plan.Instance, or(cur.Workspace, cur.Root), plan.Workspace.Name)
		} else {
			was := *cur
			prev = &was
		}
		// A workspace instance keeps the project it was made with, so data
		// made before the project became the workspace's name stays reachable.
		if plan.Workspace == nil || cur.Project == "" {
			cur.Project = plan.Project
		}
		root := plan.ID.Root
		for name := range cur.Members {
			if _, ok := plan.Members[name]; !ok {
				gone = append(gone, name)
				goneAt[cur.Members[name].Checkout] = true
			}
		}
		cur.Off, cur.Capture = plan.Off, opts.Capture
		cur.Workspace, cur.Label, cur.Member, cur.Members, cur.Hosts, cur.Env = "", "", plan.Member, plan.Members, plan.Hosts, plan.Env
		cur.Subdomains = plan.Subdomains
		cur.Profiles = plan.ComposeProfiles
		if cur.Net == 0 {
			h := fnv.New32a() // a start spread by name, so two setups' registries seldom pick one block
			h.Write([]byte(plan.Instance))
			cur.Net = r.NextNet(h.Sum32())
		}
		cur.Main, cur.Branch, cur.Preset = plan.ID.Main, plan.ID.Branch, plan.Preset.Name
		if plan.Workspace != nil {
			// Root anchors the instance to one member checkout, the first to
			// come up, for as long as a member still runs from it.
			if anchor := memberAt(plan.Members, cur.Root); anchor != "" {
				root = cur.Root
			} else if memberAt(plan.Members, root) == "" {
				root = plan.Members[plan.Member].Checkout // holt up ran where no component that is on runs
			}
			cur.Workspace, cur.Label, cur.Main, cur.Env = plan.Workspace.Name, plan.Label, plan.Label == "", nil
			cur.Member = memberAt(plan.Members, root)
			if plan.Workspace.Scoped {
				cur.Ran = slices.Compact(slices.Sorted(slices.Values(slices.Concat(cur.Ran, gone, slices.Collect(maps.Keys(plan.Members))))))
			}
			cur.Scoped, cur.Sealed, cur.Wires = plan.Workspace.Scoped, plan.Workspace.Sealed(), plan.Wires
		}
		cur.Root = root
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
				if plan.MemberWeb[name] != "" {
					continue // its port is that compose port, below
				}
				keys = append(keys, name)
				probe[name] = m.AppPort != 0
			}
			slices.Sort(keys)
		}
		owner := map[string]string{} // port key -> the service whose port it is
		if cur.Claimed {             // never checked, and still its own once a component using one is off
			cur.Checked = slices.Compact(slices.Sorted(slices.Values(slices.Concat(cur.Checked, slices.Collect(maps.Values(cur.Shared))))))
		}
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
		for _, k := range plan.outputKeys() {
			keys = append(keys, k)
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
		for name := range plan.Members {
			if svc := plan.httpService(name); svc != "" {
				cur.Ports[name] = cur.Ports[svc] // its host name routes to the service
			}
		}
		for _, name := range slices.Sorted(maps.Keys(plan.MemberWeb)) {
			key := plan.MemberWeb[name]
			if owner[key] == "" || !slices.Contains(keys, key) {
				return fmt.Errorf("member %s: web_port %s is no port the compose files publish", name, key)
			}
			cur.Ports[name] = cur.Ports[key] // its host name and PORT go to the compose port
		}
		if plan.WebPort != "" && plan.Workspace == nil {
			if owner[plan.WebPort] == "" || !slices.Contains(keys, plan.WebPort) {
				return fmt.Errorf("web_port %s is no port the compose files publish", plan.WebPort)
			}
			cur.Ports["web"] = cur.Ports[plan.WebPort]
		}
		// holt config and holt down --only route nothing: the routes stay as the last up left them.
		if opts.Config == nil && !opts.Prune {
			routes, err := routeKeys(plan, published)
			if err != nil {
				return err
			}
			cur.Routes = routes
			if !router.Off() {
				if err := hostClash(r, cur); err != nil {
					return err
				}
			}
		}
		cur.Updated = time.Now()
		inst = *cur
		if opts.Config != nil && prev != nil {
			// The record says what the instance runs, which holt config does not change: only the ports are news.
			*cur = *prev
			cur.Net, cur.Ports = inst.Net, map[string]int{}
			maps.Copy(cur.Ports, prev.Ports)
			maps.Copy(cur.Ports, inst.Ports)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	for _, m := range slices.Concat([]string{inst.Self()}, slices.Collect(maps.Keys(inst.Members))) {
		if err := os.MkdirAll(envgen.StateDir(&inst, m), 0o755); err != nil {
			return nil, nil, err
		}
	}
	vars, err := envOf(&inst, "")
	if err != nil {
		return nil, nil, err
	}
	if opts.Config != nil {
		apps, err := appsOf(plan, &inst)
		if err != nil {
			return nil, nil, err
		}
		var dedicated []catalog.Resolved
		for _, s := range plan.Services {
			if inst.Shared[s.Name] == "" {
				dedicated = append(dedicated, s)
			}
		}
		plan.relayPorts(&inst)
		// Without Secrets: a container's secret files are written only by a real up.
		spec := driver.Spec{Services: dedicated, Apps: apps, Network: plan.Network, Files: plan.ComposeSets, Profiles: plan.ComposeProfiles,
			Env: plan.ComposeEnv, Components: plan.components(&inst), Config: opts.Config}
		if len(dedicated) > 0 || len(apps) > 0 || len(plan.ComposeFiles) > 0 || len(spec.Components) > 0 {
			if err := o.Driver.Up(ctx, &inst, spec); err != nil {
				return nil, nil, err
			}
		}
		return &inst, vars, nil
	}
	if opts.Prune {
		if err := o.prune(ctx, plan, &inst, vars, gone, goneAt); err != nil {
			// What was to stop may still run: recorded as on, a retry finds it.
			return nil, nil, errors.Join(err, registry.Update(func(r *registry.Registry) error {
				if cur := r.Instances[inst.Name]; cur != nil && prev != nil {
					procs, started := cur.Procs, cur.Started
					*cur = *prev
					cur.Procs, cur.Started = procs, started
				}
				return nil
			}))
		}
		return &inst, vars, nil
	}
	runs, err := hookRuns(ctx, plan, &inst, vars)
	if err != nil {
		return nil, nil, err
	}
	// Before any hook: setup such as db:prepare may need config/master.key.
	for _, r := range runs {
		if r.main == "" || r.main == r.dir {
			continue
		}
		linked, err := gitwt.LinkFiles(r.main, r.dir, r.links)
		for _, rel := range linked {
			fmt.Fprintf(os.Stderr, "holt: linked %s from the main checkout into %s\n", rel, r.dir)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	if err := o.ensureServers(ctx, slices.Sorted(maps.Values(inst.Shared))); err != nil {
		return nil, nil, err
	}
	// Before any hook: a database before_up makes is this instance's, not another's.
	// Each server once, also one the config adds later: a retry after a failed
	// first up finds its own databases there.
	if fresh := unchecked(&inst); len(fresh) > 0 {
		if err := o.checkPrefixFree(ctx, &inst, fresh); err != nil {
			return nil, nil, err
		}
		if err := registry.Update(func(r *registry.Registry) error {
			if cur := r.Instances[inst.Name]; cur != nil {
				cur.Checked = append(cur.Checked, fresh...)
				slices.Sort(cur.Checked)
				cur.Checked = slices.Compact(cur.Checked)
			}
			return nil
		}); err != nil {
			return nil, nil, err
		}
		inst.Checked = append(inst.Checked, fresh...)
	}
	if err := runEach(runs, "before_up"); err != nil {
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
	plan.relayPorts(&inst)
	comps := plan.components(&inst)
	deliver, err := plan.deliverSecrets(ctx, &inst, vars)
	if err != nil {
		return nil, nil, err
	}
	if len(dedicated) > 0 || len(apps) > 0 || len(plan.ComposeFiles) > 0 || len(comps) > 0 {
		if err := o.Driver.Up(ctx, &inst, driver.Spec{Services: dedicated, Apps: apps, Network: plan.Network, Restore: restore, Files: plan.ComposeSets, Profiles: plan.ComposeProfiles, Env: plan.ComposeEnv, Components: comps, Secrets: deliver}); err != nil {
			return nil, nil, err
		}
	} else if len(gone) > 0 {
		// The components turned off ran the only containers: stop them all.
		if err := o.Driver.Down(ctx, &inst); err != nil {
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
	if err := writeEnvs(&inst, runs, goneAt); err != nil {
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
			o.unrouteGone(ctx, &inst, gone)
			o.unrouteStale(ctx, &inst)
		}
	}
	probeRoutes(&inst)
	// after_create runs until it succeeds once, so a failed setup is retried by the next up.
	if !inst.SetUp && restore == nil {
		if err := o.seed(ctx, plan, &inst); err != nil {
			return nil, nil, err
		}
	}
	loaded, err := o.loadDatasets(ctx, plan, &inst, runs)
	if err != nil {
		return nil, nil, err
	}
	if err := bootstrap(plan, &inst, runs, loaded); err != nil {
		return nil, nil, err
	}
	if err := afterCreate(&inst, runs); err != nil {
		return nil, nil, err
	}
	return &inst, vars, runEach(runs, "after_up")
}

// prune is UpWith's end for holt down --only: the instance's compose file,
// secret files, env files and routes without the components gone, whose
// containers the driver removes. No hook, dataset or bootstrap step runs,
// no secret is read, and nothing else starts or restarts.
func (o Orchestrator) prune(ctx context.Context, plan Plan, inst *registry.Instance, vars []envgen.Var, gone []string, goneAt map[string]bool) error {
	apps, err := appsOf(plan, inst)
	if err != nil {
		return err
	}
	var dedicated []catalog.Resolved
	for _, s := range plan.Services {
		if inst.Shared[s.Name] == "" {
			dedicated = append(dedicated, s)
		}
	}
	plan.relayPorts(inst)
	deliver, err := plan.secretFiles(inst)
	if err != nil {
		return err
	}
	comps := plan.components(inst)
	if len(dedicated) > 0 || len(apps) > 0 || len(plan.ComposeFiles) > 0 || len(comps) > 0 {
		err = o.Driver.Up(ctx, inst, driver.Spec{Services: dedicated, Apps: apps, Network: plan.Network, Files: plan.ComposeSets,
			Profiles: plan.ComposeProfiles, Env: plan.ComposeEnv, Components: comps, Secrets: deliver, Prune: true})
	} else {
		err = o.Driver.Down(ctx, inst) // the components gone ran the only containers
	}
	if err != nil {
		return err
	}
	runs, err := hookRuns(ctx, plan, inst, vars)
	if err != nil {
		return err
	}
	if err := writeEnvs(inst, runs, goneAt); err != nil {
		return err
	}
	if o.Router != nil {
		o.unrouteGone(ctx, inst, gone)
	}
	return nil
}

// relayPorts gives each relay the host port of the process it reaches.
func (p Plan) relayPorts(inst *registry.Instance) {
	if p.Network == nil {
		return
	}
	for _, w := range inst.Wires {
		if r, ok := p.Network.Relays[w.Provider]; ok && w.Service == "" && w.Port == 0 {
			r.Port = envgen.HostPort(inst, w)
			p.Network.Relays[w.Provider] = r
		}
	}
}

// writeEnvs writes each checkout's env file of the instance, and removes it
// from the checkouts only components now off ran from.
func writeEnvs(inst *registry.Instance, runs []hookRun, goneAt map[string]bool) error {
	for _, r := range runs {
		if r.app {
			continue
		}
		if err := envgen.Write(r.dir, inst.Name, r.vars, r.own); err != nil {
			return err
		}
	}
	for dir := range goneAt {
		if !slices.Contains(Checkouts(inst), dir) {
			if err := envgen.Unwrite(dir, inst.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// unrouteGone removes the routes of components turned off.
func (o Orchestrator) unrouteGone(ctx context.Context, inst *registry.Instance, gone []string) {
	for _, name := range gone {
		if err := o.Router.Remove(ctx, "holt-"+inst.Name+"-"+name); err != nil {
			warn("route of %s, now off, not removed: %v", name, err)
		}
	}
}

// memberAt is the member bound to checkout, else "".
func memberAt(members map[string]registry.Member, checkout string) string {
	for _, name := range slices.Sorted(maps.Keys(members)) {
		if checkout != "" && members[name].Checkout == checkout {
			return name
		}
	}
	return ""
}

// hookRun is one checkout's share of an instance: a single checkout's, or
// one workspace member's, with that member's own env and hooks.
type hookRun struct {
	member string // "" outside a workspace
	dir    string // its checkout
	main   string // its repo's main checkout, which link_files come from
	links  []string
	hooks  map[string][]string
	vars   []envgen.Var
	run    func(name, dir string, cmds []string) error // adds secrets, resolved once
	own    bool                                        // the checkout's own instance, which its .holt/env shows
	app    bool                                        // run by compose: gets no .holt/env
}

// hookRuns is every checkout of the instance, members in name order.
func hookRuns(ctx context.Context, plan Plan, inst *registry.Instance, vars []envgen.Var) ([]hookRun, error) {
	if plan.Workspace == nil {
		return []hookRun{{dir: inst.Root, main: plan.ID.MainRoot(), links: plan.Links, hooks: plan.Hooks, vars: vars,
			run: lazyHook(ctx, plan, vars), own: true}}, nil
	}
	var runs []hookRun
	for _, name := range slices.Sorted(maps.Keys(inst.Members)) {
		m := inst.Members[name]
		mv, err := envOf(inst, name)
		if err != nil {
			return nil, err
		}
		main := plan.Workspace.Members[name].Path
		atMain := m.Checkout == main
		runs = append(runs, hookRun{member: name, dir: m.Checkout, main: main, links: plan.MemberLinks[name], hooks: plan.MemberHooks[name],
			vars: mv, run: lazyHook(ctx, plan, mv), app: m.AppPort != 0,
			// A main checkout is the main instance's; a worktree its branch's.
			own: atMain == inst.Main && (inst.Main || inst.Label == gitwt.Slug(inst.Branch))})
	}
	return runs, nil
}

// runEach runs one hook in every checkout of the instance.
func runEach(runs []hookRun, name string) error {
	for _, r := range runs {
		if err := r.run(name, r.dir, r.hooks[name]); err != nil {
			return err
		}
	}
	return nil
}

// afterCreate runs after_create in each checkout until it succeeds there
// once. A workspace records each member in each checkout apart, so a
// member that joins later, or moves from its main checkout to a worktree,
// is set up where it now runs.
func afterCreate(inst *registry.Instance, runs []hookRun) error {
	if inst.Workspace == "" {
		if inst.SetUp {
			return nil
		}
		if err := runs[0].run("after_create", runs[0].dir, runs[0].hooks["after_create"]); err != nil {
			return err
		}
		inst.SetUp = true
		return registry.Update(func(r *registry.Registry) error {
			if cur := r.Instances[inst.Name]; cur != nil {
				cur.SetUp = true
			}
			return nil
		})
	}
	done := func(key string) error {
		return registry.Update(func(r *registry.Registry) error {
			if cur := r.Instances[inst.Name]; cur != nil {
				if cur.Done == nil {
					cur.Done = map[string]bool{}
				}
				cur.Done[key], cur.SetUp = true, true
			}
			return nil
		})
	}
	key := func(r hookRun) string { return "after_create:" + r.member + "@" + r.dir }
	// An instance set up before members were tracked apart ran only its
	// anchor member's hooks, in Root.
	if inst.SetUp && !slices.ContainsFunc(slices.Collect(maps.Keys(inst.Done)), func(k string) bool { return strings.HasPrefix(k, "after_create:") }) {
		for _, r := range runs {
			if r.dir == inst.Root {
				if err := done(key(r)); err != nil {
					return err
				}
				if inst.Done == nil {
					inst.Done = map[string]bool{}
				}
				inst.Done[key(r)] = true
			}
		}
	}
	for _, r := range runs {
		key := key(r)
		if inst.Done[key] {
			continue
		}
		if err := r.run("after_create", r.dir, r.hooks["after_create"]); err != nil {
			return err
		}
		if err := done(key); err != nil {
			return err
		}
	}
	inst.SetUp = true
	return nil
}

// DownOnly stops these components of a scenario instance and leaves the
// rest running as they are; with none left, it is Down.
func (o Orchestrator) DownOnly(ctx context.Context, t Target, names []string) (*registry.Instance, error) {
	inst, err := Find(t)
	if err != nil {
		return nil, err
	}
	if !inst.Scoped {
		return nil, fmt.Errorf("--only picks components of a scenario, and %s is no scenario's instance", inst.Name)
	}
	for _, n := range names {
		if _, ok := inst.Members[n]; !ok {
			return nil, fmt.Errorf("component %s of %s is not running; running: %s", n, inst.Name, strings.Join(slices.Sorted(maps.Keys(inst.Members)), ", "))
		}
	}
	rest := slices.DeleteFunc(slices.Sorted(maps.Keys(inst.Members)), func(n string) bool { return slices.Contains(names, n) })
	if len(rest) == 0 || inst.State != "up" {
		down, err := o.Down(ctx, t)
		if down != nil {
			down.State = "down"
		}
		return down, err
	}
	up, _, err := o.UpWith(ctx, inst.Root, UpOptions{Instance: inst.Name, Only: rest, Exact: true, Prune: true})
	if err != nil {
		return nil, err
	}
	_, err = StopStarted(inst.Name, "", names...) // their host processes have no env or route now
	return up, err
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
	if err := dropSecretFiles(inst); err != nil {
		return nil, err
	}
	o.unroute(ctx, inst)
	if _, err := StopStarted(inst.Name, ""); err != nil { // what holt start --detach left running has no services now
		return nil, err
	}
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
	if _, err := StopStarted(inst.Name, ""); err != nil {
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
	for _, dir := range Checkouts(inst) {
		if err := envgen.Unwrite(dir, inst.Name); err != nil {
			warn("%s: %v", dir, err)
		}
	}
	dropOwned(inst, true)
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

// envOf is the env of one member of the instance ("": the member whose
// checkout is Root), or of a single checkout's instance, as recorded at its
// last holt up: each member with its own port, host, preset and holt.yml env.
func envOf(inst *registry.Instance, member string) ([]envgen.Var, error) {
	svcs, err := catalog.Resolve(inst.Services)
	if err != nil {
		return nil, err
	}
	if inst.Workspace == "" {
		preset, err := presetNamed(inst.Preset, inst.Env)
		if err != nil {
			return nil, err
		}
		return envgen.Build(inst, svcs, preset)
	}
	member = or(member, inst.Member)
	m, ok := inst.Members[member]
	if !ok {
		return nil, fmt.Errorf("%s has no member %q", inst.Name, member)
	}
	name := m.Preset
	if name == "" { // recorded before members had their own
		if member == inst.Member {
			name = inst.Preset
		} else {
			name, _ = catalog.Detect(m.Checkout)
		}
	}
	preset, err := presetNamed(name, m.ManifestEnv)
	if err != nil {
		return nil, err
	}
	other := *inst
	other.Member = member
	return envgen.Build(&other, svcs, preset)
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

// ProcessOf is a process of one member of an instance ("": its own), as
// the checkout the member is bound to defines it.
func ProcessOf(inst *registry.Instance, member, name string) (catalog.Process, error) {
	if inst.Workspace == "" {
		plan, err := Resolve(inst.Root)
		if err != nil {
			return catalog.Process{}, err
		}
		if p, ok := plan.Preset.Processes[name]; ok {
			return p, nil
		}
		return catalog.Process{}, fmt.Errorf("no process %q in preset %q or holt.yml's processes", name, plan.Preset.Name)
	}
	plan, err := ResolveInstance(inst)
	if err != nil {
		return catalog.Process{}, err
	}
	member = or(member, inst.Self())
	procs, ok := plan.Processes[member]
	if !ok {
		return catalog.Process{}, fmt.Errorf("%s has no member %q", inst.Name, member)
	}
	p, ok := procs[name]
	if !ok {
		have := slices.Sorted(maps.Keys(procs))
		return catalog.Process{}, fmt.Errorf("%s of %s has no process %q (it has %s)", member, inst.Name, name, or(strings.Join(have, ", "), "none"))
	}
	return p, nil
}

// Scripts are the scripts of one member of an instance ("": its own), as
// its holt.yml and workspace file define them.
func Scripts(inst *registry.Instance, member string) (map[string]string, error) {
	if inst.Workspace == "" {
		plan, err := Resolve(inst.Root) // the component it runs, as ProcessOf reads processes
		return plan.Scripts[""], err
	}
	plan, err := ResolveInstance(inst)
	if err != nil {
		return nil, err
	}
	return plan.Scripts[or(member, inst.Self())], nil
}

// Processes names every process of a member of an instance.
func Processes(inst *registry.Instance, member string) ([]string, error) {
	plan, err := ResolveInstance(inst)
	if err != nil {
		return nil, err
	}
	if inst.Workspace == "" {
		return slices.Sorted(maps.Keys(plan.Preset.Processes)), nil
	}
	return slices.Sorted(maps.Keys(plan.Processes[or(member, inst.Self())])), nil
}

// runHook runs a stop-side hook in every checkout of the instance. A
// checkout that is gone, or whose holt.yml no longer parses, can still be
// stopped, so a failed resolve skips the hook.
func runHook(inst *registry.Instance, name string) error {
	plan, err := ResolveInstance(inst)
	if err != nil || !ownPlan(plan, inst) {
		return nil
	}
	plan.Instance = inst.Name // its own, even after its branch was renamed
	vars, err := envOf(inst, "")
	if err != nil {
		return err
	}
	runs, err := hookRuns(context.Background(), plan, inst, vars)
	if err != nil {
		return err
	}
	// A grant waiting for a person, or a credential no longer bound, must not
	// keep services from stopping. Destroy deletes data its hook may back up
	// first, so there it stops destroy.
	if err := runEach(runs, name); name == "before_down" && (errors.Is(err, ErrNotApproved) || errors.Is(err, workspace.ErrUnbound)) {
		warn("%s of %s skipped: %v", name, inst.Name, err)
	} else if err != nil {
		return err
	}
	return nil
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
	cfg := p.Secrets
	// A uses: credential's looks_like holds even when a member's holt.yml
	// or holt.local.yml supplies the value instead of the binding.
	if ws := p.Workspace; ws != nil && len(ws.LooksLike) > 0 {
		cfg.Values = maps.Clone(cfg.Values)
		for n, re := range ws.LooksLike {
			if v, ok := cfg.Values[n]; ok && v.LooksLike != re {
				v.Guard = re // as well as a layer's own looks_like, never instead
				cfg.Values[n] = v
			}
		}
	}
	// A store named with no secret of its own is the checkout's member's.
	cfg.Here = p.Member
	return &secrets.Resolver{Config: cfg, Group: p.Group, Instance: p.Instance, StateDir: registry.StateDir(), ConfigDir: config.Dir(), Dir: p.ID.Root}
}

// ResolverAs is Resolver for holt secret and dataset commands run as member
// ("": the checkout's own): a store they name with no secret of its own,
// as rekey's, is that member's, then the workspace file's.
func (p Plan) ResolverAs(member string) (*secrets.Resolver, error) {
	r := p.Resolver()
	if member == "" {
		return r, nil
	}
	if p.Workspace == nil {
		return nil, fmt.Errorf("--member names a member of a workspace, and %s is in none", p.ID.Root)
	}
	if _, ok := p.Members[member]; !ok {
		return nil, fmt.Errorf("%s has no member %q (it has %s)", p.Workspace.Name, member, strings.Join(slices.Sorted(maps.Keys(p.Members)), ", "))
	}
	r.Config.Here = member
	return r, nil
}

// SecretVars resolves the plan's secrets as env vars, in name order; purpose
// says what asked, for the audit log. vars is the instance's env, which
// mint commands see.
func (p Plan) SecretVars(ctx context.Context, purpose string, vars []envgen.Var) ([]envgen.Var, error) {
	// Before the empty case: a config with no secrets may still have widened, as its network.
	if err := approve(p, false); err != nil {
		return nil, err
	}
	if len(p.DatasetKeys) > 0 {
		// A dataset key is holt's, for loading datasets: no process gets it.
		p.Secrets.Values = maps.Clone(p.Secrets.Values)
		maps.DeleteFunc(p.Secrets.Values, func(n string, _ secrets.Value) bool { return p.DatasetKeys[n] })
	}
	if len(p.Secrets.Values) == 0 {
		return nil, nil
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

// SecretEnv resolves the secrets of the targeted instance, for a process
// holt starts in it; purpose names it in the audit log. The instance is the
// one targeted, not the one the checkout's branch names: minted values and
// the audit log are keyed on it.
func SecretEnv(ctx context.Context, t Target, purpose string) ([]envgen.Var, error) {
	inst, member, err := find(t)
	if err != nil {
		return nil, err
	}
	plan, err := ResolveInstance(inst)
	if err != nil {
		return nil, err
	}
	if !ownPlan(plan, inst) {
		// Another branch's mint would be kept under inst, and destroy could not revoke it.
		for name, v := range plan.Secrets.Values {
			if v.Mint != "" {
				return nil, fmt.Errorf("%s is on branch %s now, not %s's; its secret %s would be minted under %s, which destroy could not revoke: switch back, or holt up for the branch", inst.Root, plan.ID.Branch, inst.Name, name, inst.Name)
			}
		}
	}
	plan.Instance = inst.Name
	vars, err := envOf(inst, member)
	if err != nil {
		return nil, err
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
	// One turned off since may have minted too.
	plan, err := resolve(inst.Root, inst.Label, inst.Workspace != "", inst.Workspace, false, selection{ran: true, named: true})
	mints := func() bool { // with nothing to revoke, nothing to approve
		return slices.ContainsFunc(slices.Collect(maps.Values(plan.Secrets.Values)), func(v secrets.Value) bool { return v.Mint != "" })
	}
	if err == nil && inst.Scoped && mints() {
		// Approved here, not below: what one that is off needs now must not stop the destroy.
		named := plan
		named.Instance = inst.Name
		err = approve(named, false)
	}
	if err != nil && inst.Scoped {
		warn("secrets a component of %s now off minted, if any, may not be revoked: %v", inst.Name, err)
		plan, err = ResolveInstance(inst)
	}
	if err != nil {
		warn("minted secrets of %s, if any, were not revoked: %v", inst.Name, err)
		return nil
	}
	if !mints() {
		return nil
	}
	if !ownPlan(plan, inst) {
		why := "whose config may not say how"
		// shortcut: no proof of a rename without a reflog; record the branch's ref identity at up if this bites.
		if log, err := gitOut(inst.Root, "reflog", "show", "--format=%gs", "--end-of-options", "refs/heads/"+plan.ID.Branch); plan.ID.Branch != "" && inst.Branch != "" && err == nil && log == "" {
			why = fmt.Sprintf("and git keeps no reflog of %s (core.logAllRefUpdates, or a rename run in a bare repo), so holt cannot tell a rename of %s from a switch: if it was renamed, its minted credentials are still live; revoke them by hand", plan.ID.Branch, inst.Branch)
		}
		warn("minted secrets of %s, if any, were not revoked: %s is on another branch now, %s", inst.Name, inst.Root, why)
		return nil
	}
	plan.Instance = inst.Name // minted under it, whatever the branch is called now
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

// Checkouts is every checkout an instance runs from: Root, then each
// member's, without repeats.
func Checkouts(inst *registry.Instance) []string {
	out := []string{inst.Root}
	for _, name := range slices.Sorted(maps.Keys(inst.Members)) {
		if c := inst.Members[name].Checkout; !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// binds reports whether inst runs from checkout, and as which member ("":
// a single checkout's instance).
func binds(inst *registry.Instance, checkout string) (string, bool) {
	if inst.Workspace == "" {
		return "", inst.Root == checkout
	}
	if m := memberAt(inst.Members, checkout); m != "" {
		return m, true
	}
	return "", false
}

// find is Find, and the member to act as. The instance is, in order: the
// one named; the one the checkout's .holt/env focuses; the only one that
// runs from the checkout; the main one among several. Several left over
// is the user's choice.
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
	pick := func(inst *registry.Instance, member string) (*registry.Instance, string, error) {
		return inst, or(t.Member, member), nil
	}
	if inst := reg.Instances[envgen.Focused(id.Root)]; inst != nil {
		if member, ok := binds(inst, id.Root); ok {
			return pick(inst, member)
		}
	}
	var hits, mains []*registry.Instance
	member := map[*registry.Instance]string{}
	for _, name := range slices.Sorted(maps.Keys(reg.Instances)) {
		inst := reg.Instances[name]
		if m, ok := binds(inst, id.Root); ok {
			hits = append(hits, inst)
			member[inst] = m
			if inst.Main {
				mains = append(mains, inst)
			}
		}
	}
	switch {
	case len(hits) == 1:
		return pick(hits[0], member[hits[0]])
	case len(mains) == 1:
		return pick(mains[0], member[mains[0]])
	case len(hits) > 1:
		names := make([]string, len(hits))
		for i, h := range hits {
			names[i] = h.Name
		}
		return nil, "", fmt.Errorf("%s is a member of %s: pass --instance, or holt focus one", id.Root, strings.Join(names, ", "))
	}
	// A member worktree its branch's instance does not run from yet.
	if plan, err := Resolve(t.Dir); err == nil && plan.Workspace != nil {
		if inst := reg.Instances[plan.Instance]; inst != nil {
			return nil, "", fmt.Errorf("%s runs member %s from %s, not from here: holt up here moves it", inst.Name, plan.Member, inst.Members[plan.Member].Checkout)
		}
	}
	return nil, "", ErrNoInstance
}

// unroute drops the instance's route; a stopped router has none to drop,
// nor does one another state dir owns, since up never routed through it.
func (o Orchestrator) unroute(ctx context.Context, inst *registry.Instance) {
	if o.Router == nil {
		return
	}
	for _, rt := range router.InstanceRoutes(inst) {
		if err := o.Router.Remove(ctx, rt.ID); err != nil {
			if !errors.Is(err, router.ErrDown) && !errors.Is(err, router.ErrForeign) {
				warn("route for %s not removed: %v", rt.Host, err)
			}
			return
		}
	}
	// Those of an entry since dropped too: a failed up may have left one.
	none := *inst
	none.Routes = nil
	o.unrouteStale(ctx, &none)
}

func warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "holt: warning: "+format+"\n", args...)
}

// ownPlan says plan, resolved from inst's checkout, is inst's own config:
// its name matches, or the checkout's branch is the one inst was made on,
// renamed, as its reflog records. A switch to another branch, even after
// inst's was deleted, is not: that branch's hooks and secrets are not inst's.
func ownPlan(plan Plan, inst *registry.Instance) bool {
	if plan.Instance == inst.Name {
		return true
	}
	if inst.Branch == "" || plan.ID.Branch == "" {
		return false
	}
	log, err := gitOut(inst.Root, "reflog", "show", "--date=unix", "--format=%gd %gs", "--end-of-options", "refs/heads/"+plan.ID.Branch)
	if err != nil {
		return false
	}
	// Only a rename since inst was made: an older one was of another branch
	// that happened to share the name.
	for _, line := range strings.Split(log, "\n") {
		sel, subject, _ := strings.Cut(line, " ")
		_, at, _ := strings.Cut(sel, "@{")
		when, err := strconv.ParseInt(strings.TrimSuffix(at, "}"), 10, 64)
		if err == nil && when >= inst.Created.Unix() && strings.Contains(subject, "renamed refs/heads/"+inst.Branch+" to ") {
			return true
		}
	}
	return false
}

// defaultProject is id's DefaultProject, unless the repo's instances were
// made under its LegacyProject: those keep their name, so their volumes and
// databases stay theirs. A bare repo or submodule's name, its own folder's,
// is refused when another repo of that name has instances or data under it,
// which it would otherwise share.
func defaultProject(id gitwt.Identity) (string, error) {
	p, old := id.DefaultProject(), id.LegacyProject()
	if p == old {
		return p, nil
	}
	reg, err := registry.Read()
	if err != nil {
		return p, nil
	}
	if reg.Legacy[id.CommonDir] != "" {
		return reg.Legacy[id.CommonDir], nil
	}
	for _, inst := range reg.Instances {
		if inst.Project != old || inst.Workspace != "" {
			continue
		}
		if o, err := gitwt.Identify(inst.Root); err == nil && o.CommonDir == id.CommonDir {
			registry.Update(func(r *registry.Registry) error {
				if r.Legacy == nil {
					r.Legacy = map[string]string{}
				}
				r.Legacy[id.CommonDir] = old
				return nil
			})
			return old, nil
		}
	}
	for _, inst := range reg.Instances {
		if inst.Project != p || inst.Workspace != "" {
			continue
		}
		if o, err := gitwt.Identify(inst.Root); err == nil && o.CommonDir != id.CommonDir {
			return "", fmt.Errorf("project %s is already that of %s, another repo of the same name: set project: in holt.local.yml", p, inst.Root)
		}
	}
	for dir, name := range reg.Legacy {
		if _, err := os.Stat(dir); err == nil && name == p && dir != id.CommonDir {
			return "", fmt.Errorf("project %s is already that of the repo at %s, another repo: set project: in holt.local.yml", p, dir)
		}
	}
	legacyData(reg, p, old)
	return p, nil
}

// legacyData warns, until the repo has an instance under its new name, of
// snapshots or approvals under its old one. They are not taken over by
// themselves: the old name was shared by every bare repo in one folder, and
// every submodule, so they may be another repo's.
func legacyData(reg *registry.Registry, p, old string) {
	for _, inst := range reg.Instances {
		if inst.Project == p {
			return
		}
	}
	var found []string
	for id := range reg.Snapshots {
		if g, _ := SnapshotGroup(id); g == old {
			found = append(found, "snapshot "+id)
		}
	}
	if _, err := os.Stat(approvalPath(old)); err == nil {
		found = append(found, "approvals")
	}
	if len(found) > 0 {
		slices.Sort(found)
		warn("this repo's project is now %s; %s under %s, its old name, stay there: if they are this repo's, set project: %s in holt.local.yml", p, strings.Join(found, ", "), old, old)
	}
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
// defaults to config.yml's worktrees template, <project>-<branch slug> beside
// the main checkout unless set. base is
// where a new branch starts (default: the current checkout's HEAD).
func (o Orchestrator) WorktreeNew(ctx context.Context, dir, branch, path, base string) (string, *registry.Instance, error) {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return "", nil, err
	}
	if path == "" {
		main := id.MainRoot()
		if main == "" {
			return "", nil, errors.New("this bare repo has no worktree on its default branch to put the new one beside: add one, or pass --path")
		}
		cfg, err := config.Load()
		if err != nil {
			return "", nil, err
		}
		if id.Bare && cfg.Worktrees == "" {
			cfg.Worktrees = "../{branch}" // beside the default branch's, as ghq --clean-bare lays them out
		}
		m, err := manifest.Load(main)
		if err != nil {
			return "", nil, err
		}
		project := gitwt.Slug(m.Project)
		if project == "" {
			if project, err = defaultProject(id); err != nil {
				return "", nil, err
			}
		}
		if path, err = cfg.WorktreePath(main, project, gitwt.Slug(branch), gitwt.Origin(main)); err != nil {
			return "", nil, err
		}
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
		if wt.Branch != "" && wt.Branch == name || wt.Path == abs {
			if wt.Main {
				return wt, errors.New("that is the main checkout; holt wt rm removes linked worktrees only")
			}
			return wt, nil
		}
	}
	return gitwt.Worktree{}, fmt.Errorf("no worktree for %q: holt wt ls lists them", name)
}

// WorktreeRm removes a worktree and the instances that run from it. A
// workspace instance that another member still runs from a worktree is
// kept: the member goes back to its main checkout, and the instance, unless
// it is down, comes up again once the worktree is gone. Local changes stop it before
// anything is deleted, unless force. It returns the instances it kept.
func (o Orchestrator) WorktreeRm(ctx context.Context, dir string, wt gitwt.Worktree, force bool) ([]string, error) {
	if why := gitwt.Unremovable(wt, force); why != "" {
		return nil, fmt.Errorf("%s cannot be removed, so nothing was: %s", wt.Path, why)
	}
	if !force {
		dirty, err := gitwt.Dirty(wt.Path)
		if err != nil {
			return nil, err
		}
		if dirty != "" {
			return nil, fmt.Errorf("%s has changes or untracked files, so nothing was removed:\n%s\ncommit or discard them, or pass --force", wt.Path, dirty)
		}
	}
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, name := range slices.Sorted(maps.Keys(reg.Instances)) {
		inst := reg.Instances[name]
		member, ok := binds(inst, wt.Path)
		if !ok {
			continue
		}
		// A workspace instance is the worktree's own only when it is its
		// branch's; the main or a labeled one was merely bound there.
		own := inst.Workspace == "" || !inst.Main && wt.Branch != "" && inst.Label == gitwt.Slug(wt.Branch)
		if inst.Workspace != "" && (!own || othersOnWorktrees(inst, member)) {
			var moved []string
			for name, m := range inst.Members {
				if m.Checkout == wt.Path {
					moved = append(moved, name)
				}
			}
			if err := detach(inst, member); err != nil {
				return kept, err
			}
			if _, err := StopStarted(inst.Name, "", moved...); err != nil { // they run from the worktree that goes
				return kept, err
			}
			kept = append(kept, inst.Name)
			continue
		}
		if _, err := o.Destroy(ctx, Target{Instance: inst.Name}); err != nil {
			return kept, err
		}
	}
	// The instances are gone or moved, and their env files in .holt too;
	// force only covers what the caller already agreed to lose.
	if err := gitwt.RemoveWorktree(dir, wt.Path, force); err != nil {
		return kept, err
	}
	for _, name := range kept {
		inst := reg.Instances[name]
		if inst.State == "down" {
			continue
		}
		opts := UpOptions{Instance: name}
		if len(inst.Off) > 0 { // what is off stays off
			opts.Only, opts.Exact = slices.Sorted(maps.Keys(inst.Members)), true
		}
		if _, _, err := o.UpWith(ctx, "", opts); err != nil {
			warn("%s keeps running without %s, but did not come up again: %v; run holt up --instance %s", name, wt.Path, err, name)
		}
	}
	return kept, nil
}

// othersOnWorktrees reports whether a member runs from a worktree other than
// member's, not a main checkout.
func othersOnWorktrees(inst *registry.Instance, member string) bool {
	for name, m := range inst.Members {
		if name == member || atRef(inst, name) || m.Checkout == inst.Members[member].Checkout {
			continue
		}
		if id, err := gitwt.Identify(m.Checkout); err == nil && !id.Main {
			return true
		}
	}
	return false
}

// detach moves a member of a workspace instance, and every other in the same
// checkout, back to its main checkout and drops the instance's env from the
// checkout it leaves.
func detach(inst *registry.Instance, member string) error {
	old := inst.Members[member].Checkout
	id, err := gitwt.Identify(old)
	if err != nil {
		return err
	}
	main := id.MainRoot()
	err = registry.Update(func(r *registry.Registry) error {
		cur := r.Instances[inst.Name]
		if cur == nil {
			return nil
		}
		for name, m := range cur.Members {
			if m.Checkout == old {
				m.Checkout, m.Pinned = main, false
				cur.Members[name] = m
			}
		}
		if cur.Root == old {
			cur.Root = main
			for _, name := range slices.Sorted(maps.Keys(cur.Members)) {
				if c := cur.Members[name].Checkout; name != member && !atRef(cur, name) {
					if wid, err := gitwt.Identify(c); err == nil && !wid.Main {
						cur.Root, cur.Member = c, name
						break
					}
				}
			}
		}
		*inst = *cur
		return nil
	})
	if err != nil {
		return err
	}
	return envgen.Unwrite(old, inst.Name)
}

// Bind runs a member of a workspace instance from checkout, and keeps it
// there (pinned) until bound again; the instance comes up again.
func (o Orchestrator) Bind(ctx context.Context, t Target, member, checkout string) (*registry.Instance, error) {
	inst, _, err := find(t)
	if err != nil {
		return nil, err
	}
	if inst.Workspace == "" {
		return nil, fmt.Errorf("%s is no workspace instance: holt bind moves a member of one", inst.Name)
	}
	old, ok := inst.Members[member]
	if !ok {
		return nil, fmt.Errorf("%s has no member %q", inst.Name, member)
	}
	abs, err := filepath.Abs(checkout)
	if err != nil {
		return nil, err
	}
	id, err := gitwt.Identify(abs)
	if err != nil {
		return nil, err
	}
	// A worktree holt keeps at a ref: up would move it back to the ref, and no destroy would remove it.
	if wts, err := filepath.EvalSymlinks(filepath.Join(registry.StateDir(), "worktrees")); err == nil && strings.HasPrefix(id.Root, wts+string(filepath.Separator)) {
		return nil, fmt.Errorf("%s is a worktree holt keeps at a scenario ref; bind a checkout of your own (git worktree add)", id.Root)
	}
	was, err := gitwt.Identify(old.Checkout)
	if err == nil && was.CommonDir != id.CommonDir {
		return nil, fmt.Errorf("%s is not a checkout of member %s's repo (%s)", id.Root, member, was.MainRoot())
	}
	// Work done in holt's ref worktree is never deleted: it stays where it is,
	// marked so a later up or destroy of this instance neither reuses nor removes it.
	var why string
	if atRef(inst, member) && old.Checkout != id.Root {
		if why = unsaved(old.Checkout); why != "" {
			mark := keptMark(inst.Name, member)
			if err := os.MkdirAll(filepath.Dir(mark), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(mark, []byte(old.Checkout+"\n"), 0o644); err != nil {
				return nil, err
			}
		}
	}
	if err := registry.Update(func(r *registry.Registry) error {
		cur := r.Instances[inst.Name]
		if cur == nil {
			return fmt.Errorf("no instance %q", inst.Name)
		}
		m := cur.Members[member]
		// The user's checkout: no longer holt's worktree at a ref, nor an image.
		m.Checkout, m.Pinned, m.Owned, m.Ref, m.Image = id.Root, true, false, "", ""
		cur.Members[member] = m
		if cur.Root == old.Checkout {
			cur.Root = id.Root
		}
		return nil
	}); err != nil {
		if why != "" {
			os.Remove(keptMark(inst.Name, member))
		}
		return nil, err
	}
	if old.Checkout != id.Root {
		if err := envgen.Unwrite(old.Checkout, inst.Name); err != nil {
			warn("%s: %v", old.Checkout, err)
		}
		if why != "" {
			warn("%s, holt's worktree member %s ran from, %s, so it stays, and holt no longer uses it: git worktree remove --force %s once done with it", old.Checkout, member, why, old.Checkout)
		} else {
			dropOwned(&registry.Instance{Name: inst.Name, Members: map[string]registry.Member{member: old}}, false)
		}
	}
	up, _, err := o.UpWith(ctx, "", UpOptions{Instance: inst.Name})
	return up, err
}

// Focus makes the instance the one the checkout's .holt/env shows.
func Focus(dir, instance string) error {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return err
	}
	reg, err := registry.Read()
	if err != nil {
		return err
	}
	inst := reg.Instances[instance]
	if inst == nil {
		return fmt.Errorf("no instance %q: holt ls lists them", instance)
	}
	if _, ok := binds(inst, id.Root); !ok {
		return fmt.Errorf("%s does not run from %s", instance, id.Root)
	}
	return envgen.Focus(id.Root, instance)
}

// Bound is every instance that runs from the checkout at dir, by name.
func Bound(dir string) ([]*registry.Instance, error) {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return nil, err
	}
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	var out []*registry.Instance
	for _, name := range slices.Sorted(maps.Keys(reg.Instances)) {
		if _, ok := binds(reg.Instances[name], id.Root); ok {
			out = append(out, reg.Instances[name])
		}
	}
	return out, nil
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
		if wired := envgen.WireEnv(inst, name, true); len(wired) > 0 {
			if env == nil {
				env = map[string]string{}
			}
			maps.Copy(env, wired)
		}
		apps = append(apps, driver.App{
			Name:       name,
			Context:    filepath.Join(plan.Members[name].Checkout, m.Compose.Build),
			Dockerfile: m.Compose.Dockerfile,
			Port:       m.Compose.Port,
			Env:        env,
			Image:      plan.Members[name].Image,
		})
	}
	slices.SortFunc(apps, func(a, b driver.App) int { return strings.Compare(a.Name, b.Name) })
	return apps, nil
}

// bootstrap runs the workspace's steps in order, each in its member's
// checkout (default: the anchor member, whose checkout is Root) with that
// member's env plus secrets; done_when checks get the env alone, so a
// skipped step resolves none. A step marked once is recorded when it
// succeeds; done_when exiting 0 skips a step. A step after a dataset is
// recorded under that dataset's sha256, so it runs again for a new file, and
// whenever loaded says the dataset loaded on this up.
func bootstrap(plan Plan, inst *registry.Instance, runs []hookRun, loaded map[string]bool) error {
	if plan.Workspace == nil {
		return nil
	}
	for _, step := range plan.Workspace.Bootstrap {
		done, once := step.Name, step.Once
		if step.After != "" {
			done, once = step.Name+" after "+plan.Workspace.Datasets[step.After].SHA256, true
		}
		if once && inst.Done[done] && !loaded[step.After] {
			continue
		}
		member := or(step.In, inst.Member)
		i := slices.IndexFunc(runs, func(r hookRun) bool { return r.member == member })
		if i < 0 {
			return fmt.Errorf("bootstrap %s: no member %q", step.Name, member)
		}
		r := runs[i]
		if step.DoneWhen != "" && hooks.Check(r.dir, step.DoneWhen, r.vars) {
			continue
		}
		if err := r.run("bootstrap "+step.Name, r.dir, []string{step.Run}); err != nil {
			return err
		}
		if once {
			if err := markDone(inst, done); err != nil {
				return err
			}
		}
	}
	return nil
}

// markDone records that the instance's data holds what step made, so a
// snapshot of it carries that and a later up skips the step.
func markDone(inst *registry.Instance, step string) error {
	return registry.Update(func(r *registry.Registry) error {
		if cur := r.Instances[inst.Name]; cur != nil {
			if cur.Done == nil {
				cur.Done = map[string]bool{}
			}
			cur.Done[step] = true
		}
		return nil
	})
}

// loadDatasets pipes each dataset, fetched, checked and decrypted, into its
// run, in its member's checkout or its service's container, the first time
// the instance needs that file: recorded under the file's sha256, so a
// snapshot carries it and a new file loads again. done_when can only add
// loads: a recorded dataset whose test fails loads again, as one written into
// a checkout does in a worktree made from a snapshot, which holds volumes
// only. The run gets the instance's env, not its secrets; the key is read for
// the decryption only. It returns the datasets that loaded.
func (o Orchestrator) loadDatasets(ctx context.Context, plan Plan, inst *registry.Instance, runs []hookRun) (map[string]bool, error) {
	loaded := map[string]bool{}
	if plan.Workspace == nil {
		return loaded, nil
	}
	sets := plan.Workspace.Datasets
	for _, name := range slices.Sorted(maps.Keys(sets)) {
		d := sets[name]
		member := or(d.In, inst.Member)
		i := slices.IndexFunc(runs, func(r hookRun) bool { return r.member == member })
		if i < 0 {
			return nil, fmt.Errorf("dataset %s: no member %q", name, member)
		}
		r := runs[i]
		done := "dataset " + name + " " + d.SHA256
		if inst.Done[done] && (d.DoneWhen == "" || hooks.Check(r.dir, d.DoneWhen, r.vars)) {
			continue
		}
		if err := loadDataset(ctx, o, plan, inst, name, d, r); err != nil {
			return nil, fmt.Errorf("dataset %s: %w; fix it and run holt up again", name, err)
		}
		if err := markDone(inst, done); err != nil {
			return nil, err
		}
		loaded[name] = true
	}
	return loaded, nil
}

func loadDataset(ctx context.Context, o Orchestrator, plan Plan, inst *registry.Instance, name string, d dataset.Dataset, r hookRun) error {
	argv := []string{"sh", "-c", d.Run}
	if d.Service != "" {
		c, err := o.console()
		if err != nil {
			return err
		}
		on, err := runsOn(inst, d.Service)
		if err != nil {
			return err
		}
		if argv, err = c.ExecCommand(on, d.Service, argv, false); err != nil {
			return err
		}
	}
	path, err := dataset.Fetch(ctx, d.URL, d.SHA256, downloads())
	if err != nil {
		return err
	}
	var key []byte
	if d.Key != "" {
		if err := approve(plan, false); err != nil {
			return err
		}
		res := plan.Resolver()
		res.For, res.Vars = "dataset "+name, pairs(r.vars)
		if key, err = res.Value(ctx, d.Key); err != nil {
			return err
		}
	}
	in, err := dataset.Open(path, key)
	if err != nil {
		return err
	}
	defer in.Close()
	fmt.Fprintf(os.Stderr, "holt: dataset %s: %s\n", name, d.Run)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = r.dir, hooks.Environ(r.vars)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, os.Stderr, os.Stderr
	return cmd.Run()
}
