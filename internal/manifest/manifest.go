// Package manifest reads holt.yml and holt.local.yml, rejecting unknown keys.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/secrets"
)

type Manifest struct {
	Project   string                 `yaml:"project"`
	Preset    string                 `yaml:"preset"` // "none" turns detection off
	Services  map[string]ServiceOpts `yaml:"services"`
	Hooks     map[string][]string    `yaml:"hooks"`      // replaces the preset's list per hook
	Processes map[string]Process     `yaml:"processes"`  // replaces the preset's per process
	Scripts   map[string]string      `yaml:"scripts"`    // commands holt script runs, with arguments; no PORT
	Env       map[string]string      `yaml:"env"`        // templated as a preset's env, over it
	LinkFiles []string               `yaml:"link_files"` // added to the preset's
	Seed      Seed                   `yaml:"seed"`
	Workspace string                 `yaml:"workspace"` // picks one when the repo is in several; "none" opts out
	Secrets   secrets.Config         `yaml:"secrets"`
	// ComposeFiles are compose files the repo already has, relative to its
	// root; their services run in the instance beside the catalog's.
	ComposeFiles []string `yaml:"compose_files"`
	// ComposeProfiles turns on these profiles of the compose files, as
	// docker compose --profile does; services in no profile always run.
	ComposeProfiles []string `yaml:"compose_profiles"`
	// WebPort is the port key of a compose_files port, such as gateway,
	// that serves this checkout's web: its route and web port go there.
	WebPort string `yaml:"web_port"`
	// WebSubdomains routes every <label>.<host> to the checkout's web too,
	// for an app that picks a tenant or page from the first host label.
	WebSubdomains bool `yaml:"web_subdomains"`
	// Routes gives compose or catalog services that serve HTTP a hostname
	// each through the router: the service, and the container port(s) it
	// serves HTTP on.
	Routes map[string]RoutePorts `yaml:"routes"`

	// Provides and Needs make the file one component of a scenario: what
	// other components may reach of it, and the inputs it takes from them.
	Provides map[string]Provide `yaml:"provides"`
	Needs    map[string]Need    `yaml:"needs"`
	// SecretsEnv has holt load delivered secret files into the env of the
	// component's containers before their entrypoint, for apps that read
	// env vars only.
	SecretsEnv bool `yaml:"secrets_env"`
	// Components are the units the repo can run, by name; a file without
	// them is one component named after the repo.
	Components map[string]Component `yaml:"components"`

	Root string `yaml:"-"` // the checkout the file is in
}

// Seed is how a new instance's databases start: prepare (empty, left to
// hooks such as db:prepare) or clone (copied from another instance first).
type Seed struct {
	Strategy string `yaml:"strategy"`
	From     string `yaml:"from"` // instance to clone; default the main checkout's
}

// Process is a command holt start starts, such as web. It is written as the
// command alone, or with scope: checkout for one copy per checkout however
// many instances use it (an asset watcher building into the shared tree).
type Process struct {
	Cmd   string `yaml:"cmd"`
	Scope string `yaml:"scope"` // instance (default) or checkout
}

func (p *Process) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		p.Cmd = n.Value
		return nil
	}
	type plain Process
	if err := n.Decode((*plain)(p)); err != nil {
		return err
	}
	if p.Scope != "" && p.Scope != "instance" && p.Scope != "checkout" {
		return fmt.Errorf("line %d: scope %q: use instance or checkout", n.Line, p.Scope)
	}
	return nil
}

// RoutePorts are the container ports a routes: entry names: one, or a list
// whose first gets the service's own hostname and the rest <service>-<port>.
type RoutePorts []int

func (r *RoutePorts) UnmarshalYAML(n *yaml.Node) error {
	var ports []int
	if n.Kind == yaml.ScalarNode {
		var p int
		if err := n.Decode(&p); err != nil {
			return fmt.Errorf("line %d: routes: want a container port, as mailpit: 8025", n.Line)
		}
		ports = []int{p}
	} else if err := n.Decode(&ports); err != nil {
		return fmt.Errorf("line %d: routes: want a container port or a list of them", n.Line)
	}
	for i, p := range ports {
		if p < 1 || p > 65535 {
			return fmt.Errorf("line %d: routes: port %d is no port", n.Line, p)
		}
		if slices.Contains(ports[:i], p) {
			return fmt.Errorf("line %d: routes: port %d twice", n.Line, p)
		}
	}
	if len(ports) == 0 {
		return fmt.Errorf("line %d: routes: name a container port", n.Line)
	}
	*r = ports
	return nil
}

// Component is one runnable unit of a repo: a holt.yml's own keys, kept
// apart per component.
type Component struct {
	Preset          string                 `yaml:"preset"`
	Services        map[string]ServiceOpts `yaml:"services"`
	Hooks           map[string][]string    `yaml:"hooks"`
	Processes       map[string]Process     `yaml:"processes"`
	Scripts         map[string]string      `yaml:"scripts"`
	Env             map[string]string      `yaml:"env"`
	LinkFiles       []string               `yaml:"link_files"`
	Compose         []string               `yaml:"compose"` // compose files, relative to the repo
	ComposeProfiles []string               `yaml:"compose_profiles"`
	WebPort         string                 `yaml:"web_port"`
	Provides        map[string]Provide     `yaml:"provides"`
	Needs           map[string]Need        `yaml:"needs"`
	SecretsEnv      bool                   `yaml:"secrets_env"`
}

// Provide is an endpoint a component offers: one of its host processes'
// port, or a port of one of its compose services.
type Provide struct {
	Process string `yaml:"process"`
	Service string `yaml:"service"`
	Port    int    `yaml:"port"` // the compose service's container port
	Kind    string `yaml:"kind"` // default: the output's name (http, sftp, ...)
}

// Need is an input a component takes, as an env var of that name.
type Need struct {
	Kind     string `yaml:"kind"`
	Optional bool   `yaml:"optional"`
}

// UnmarshalYAML takes a bare version as well, as in postgres: "16".
func (o *ServiceOpts) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		o.Version = n.Value
		return nil
	}
	type plain ServiceOpts
	return n.Decode((*plain)(o))
}

type ServiceOpts struct {
	Version string `yaml:"version"`
	// Isolation is dedicated (a server per instance, the default) or shared
	// (one server per workspace or project, a database per instance).
	Isolation string `yaml:"isolation"`
	// Driver is compose (the default) or native: a host process from mise.
	Driver string `yaml:"driver"`
}

var warned sync.Map // roots already warned of a tracked holt.local.yml, once per run

// Load reads holt.yml then holt.local.yml from root; the local file wins per key.
// Neither file is required.
func Load(root string) (Manifest, error) {
	m := Manifest{Services: map[string]ServiceOpts{}, Hooks: map[string][]string{}, Root: root}
	for _, name := range []string{"holt.yml", "holt.local.yml"} {
		var part Manifest
		ok, err := read(filepath.Join(root, name), &part)
		if err != nil {
			return m, err
		}
		if !ok {
			continue
		}
		if name == "holt.local.yml" {
			// Best effort: outside git there is nothing to do. It may hold secrets.
			if err := gitwt.Exclude(root, name); errors.Is(err, gitwt.ErrTracked) {
				if _, seen := warned.LoadOrStore(root, true); !seen {
					fmt.Fprintf(os.Stderr, "holt: warning: %s is tracked by git, so it is committed with any secret in it: run git rm --cached holt.local.yml, commit, and rotate any secret it ever held\n", filepath.Join(root, name))
				}
			}
		}
		if part.Project != "" {
			m.Project = part.Project
		}
		if part.Preset != "" {
			m.Preset = part.Preset
		}
		for k, v := range part.Services {
			m.Services[k] = v
		}
		for k, v := range part.Hooks {
			m.Hooks[k] = v
		}
		for k, v := range part.Env {
			if m.Env == nil {
				m.Env = map[string]string{}
			}
			m.Env[k] = v
		}
		for k, v := range part.Processes {
			if m.Processes == nil {
				m.Processes = map[string]Process{}
			}
			m.Processes[k] = v
		}
		if err := CheckScripts(part.Scripts); err != nil {
			return m, fmt.Errorf("%s: %w", filepath.Join(root, name), err)
		}
		for _, c := range part.Components {
			if err := CheckScripts(c.Scripts); err != nil {
				return m, fmt.Errorf("%s: %w", filepath.Join(root, name), err)
			}
		}
		for k, v := range part.Scripts {
			if m.Scripts == nil {
				m.Scripts = map[string]string{}
			}
			m.Scripts[k] = v
		}
		m.LinkFiles = append(m.LinkFiles, part.LinkFiles...)
		m.ComposeProfiles = append(m.ComposeProfiles, part.ComposeProfiles...)
		if part.WebPort != "" {
			m.WebPort = part.WebPort
		}
		m.WebSubdomains = m.WebSubdomains || part.WebSubdomains
		for k, v := range part.Routes {
			if len(v) == 0 { // routes: { mailpit: } never reaches UnmarshalYAML
				return m, fmt.Errorf("%s: routes: %s names no container port, as mailpit: 8025 does", filepath.Join(root, name), k)
			}
			if m.Routes == nil {
				m.Routes = map[string]RoutePorts{}
			}
			m.Routes[k] = v
		}
		for _, f := range part.ComposeFiles {
			if !filepath.IsAbs(f) {
				f = filepath.Join(root, f)
			}
			m.ComposeFiles = append(m.ComposeFiles, f)
		}
		if part.Workspace != "" {
			m.Workspace = part.Workspace
		}
		for k, v := range part.Provides {
			if m.Provides == nil {
				m.Provides = map[string]Provide{}
			}
			m.Provides[k] = v
		}
		for k, v := range part.Needs {
			if m.Needs == nil {
				m.Needs = map[string]Need{}
			}
			m.Needs[k] = v
		}
		m.SecretsEnv = m.SecretsEnv || part.SecretsEnv
		for k, v := range part.Components { // holt.local.yml replaces a component whole
			if m.Components == nil {
				m.Components = map[string]Component{}
			}
			m.Components[k] = v
		}
		if part.Seed.Strategy != "" {
			m.Seed.Strategy = part.Seed.Strategy
		}
		if part.Seed.From != "" {
			m.Seed.From = part.Seed.From
		}
		if lit := part.Secrets.HasLiterals(); len(lit) > 0 && name == "holt.yml" {
			return m, fmt.Errorf("%s: secret %s holds a literal value; put it in holt.local.yml, which holt adds to .git/info/exclude when it reads it", filepath.Join(root, name), lit[0])
		}
		m.Secrets = m.Secrets.Merge(part.Secrets.InCheckout(root))
	}
	return m, nil
}

// CheckScripts refuses a script with no command: holt script would run its
// first argument in its place.
func CheckScripts(scripts map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(scripts)) {
		if strings.TrimSpace(scripts[name]) == "" {
			return fmt.Errorf("script %s has no command", name)
		}
	}
	return nil
}

func read(path string, into *Manifest) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(into); err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}

// Component is the manifest of one component: name's keys of components:
// in place of the file's own, or the file itself when it has none (one
// component named implicit). An empty name picks the only component, else
// the one named implicit. Project, secrets, seed and workspace stay the
// file's.
func (m Manifest) Component(name, implicit string) (Manifest, string, error) {
	if len(m.Components) == 0 {
		if name != "" && name != implicit {
			return m, "", fmt.Errorf("%s: no component %q; its holt.yml has no components:, so it is one component, %s", m.Root, name, implicit)
		}
		return m, implicit, nil
	}
	if name == "" {
		switch _, ok := m.Components[implicit]; {
		case len(m.Components) == 1:
			for k := range m.Components {
				name = k
			}
		case ok:
			name = implicit
		default:
			names := make([]string, 0, len(m.Components))
			for k := range m.Components {
				names = append(names, k)
			}
			sort.Strings(names)
			return m, "", fmt.Errorf("%s has components %s: name one, as %s/<component>", m.Root, strings.Join(names, ", "), implicit)
		}
	}
	c, ok := m.Components[name]
	if !ok {
		return m, "", fmt.Errorf("%s: no component %q in holt.yml's components", m.Root, name)
	}
	out := m
	out.Components = nil
	out.Preset, out.Hooks, out.Processes, out.Scripts, out.Env, out.LinkFiles = c.Preset, c.Hooks, c.Processes, c.Scripts, c.Env, c.LinkFiles
	out.Services = c.Services
	if out.Services == nil {
		out.Services = map[string]ServiceOpts{}
	}
	if out.Hooks == nil {
		out.Hooks = map[string][]string{}
	}
	out.ComposeFiles, out.ComposeProfiles, out.WebPort = nil, c.ComposeProfiles, c.WebPort
	for _, f := range c.Compose {
		if !filepath.IsAbs(f) {
			f = filepath.Join(m.Root, f)
		}
		out.ComposeFiles = append(out.ComposeFiles, f)
	}
	out.Provides, out.Needs, out.SecretsEnv = c.Provides, c.Needs, c.SecretsEnv
	return out, name, nil
}
