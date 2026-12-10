// Package workspace reads workspace files: one environment spanning several
// repos, kept outside all of them in ~/.config/holt/workspaces/<name>.yml.
package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/secrets"
)

type Workspace struct {
	Name      string                          `yaml:"name"`
	Members   map[string]Member               `yaml:"members"`
	Services  map[string]manifest.ServiceOpts `yaml:"services"`
	Bootstrap []Step                          `yaml:"bootstrap"`
	Network   *Network                        `yaml:"network"`
	Secrets   secrets.Config                  `yaml:"secrets"`
	// ComposeFiles run beside the members' own, so a repo needs no
	// infrastructure files; relative to the workspace file, absolute once loaded.
	ComposeFiles []string `yaml:"compose_files"`
	File         string   `yaml:"-"`

	// Set for a scenario file.
	Scoped bool   `yaml:"-"` // compose services are named per component
	Wires  []Wire `yaml:"-"`
	Data   Data   `yaml:"-"`
}

// Member is one repo of the workspace. Without compose it runs on the host,
// as a project of its own would; with compose holt builds and runs it.
type Member struct {
	Path    string            `yaml:"path"` // its main checkout
	Env     map[string]string `yaml:"env"`  // templated: .Services, .Members
	Compose *App              `yaml:"compose"`
	// WebPort is a compose port key that serves the member's web, as
	// web_port in its holt.yml does; this one wins.
	WebPort string `yaml:"web_port"`
	// The component of the repo it runs; empty: the repo's only one, or the
	// one named after it (Repo, else the member's own name).
	Component string `yaml:"component"`

	Repo  string `yaml:"-"` // a scenario's repos.yml name
	URL   string `yaml:"-"` // where repos.yml says it is cloned from
	Ref   string `yaml:"-"` // a scenario's default binding to a git ref
	Image string `yaml:"-"` // a scenario's default binding to an image
}

// Implicit is the name of the component a repo without components: is.
func (m Member) Implicit(member string) string {
	if m.Repo != "" {
		return m.Repo
	}
	return member
}

// App is a member that runs in a container built from its checkout.
type App struct {
	Build      string            `yaml:"build"`      // context dir, relative to the checkout
	Dockerfile string            `yaml:"dockerfile"` // relative to the context; default Dockerfile
	Port       int               `yaml:"port"`       // container port it serves on
	Env        map[string]string `yaml:"env"`        // templated; .Services.x.Internal reaches a service
}

// Step is one bootstrap step: a shell command run in a member's checkout
// with the instance's env, after services are up and before after_create.
type Step struct {
	Name     string `yaml:"name"`
	In       string `yaml:"in"` // member; default the checkout holt up ran in
	Run      string `yaml:"run"`
	Once     bool   `yaml:"once"`      // never again once it has succeeded
	DoneWhen string `yaml:"done_when"` // shell; exit 0 means skip
}

// Dir is the workspaces folder of holt's config dir.
func Dir() string { return filepath.Join(config.Dir(), "workspaces") }

// Files is every workspace file: Dir's, then those of config.yml's
// workspace_dirs in order (a team repo's, say). A name already found wins,
// so a file in Dir overrides a shared one of the same name.
func Files() ([]string, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, dir := range slices.Concat([]string{Dir()}, c.WorkspaceDirs, c.Scenarios) {
		files, err := filepath.Glob(filepath.Join(expand(dir, config.Dir()), "*.yml"))
		if err != nil {
			return nil, err
		}
		sort.Strings(files)
		for _, f := range files {
			if name := filepath.Base(f); !seen[name] && name != "repos.yml" {
				seen[name] = true
				out = append(out, f)
			}
		}
	}
	return out, nil
}

// All reads every workspace file, by name.
func All() ([]*Workspace, error) {
	files, err := Files()
	if err != nil {
		return nil, err
	}
	var out []*Workspace
	for _, f := range files {
		ws, err := Load(f)
		if err != nil {
			return nil, err
		}
		out = append(out, ws)
	}
	return out, nil
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Load reads and checks one workspace file. Unknown keys are rejected.
func Load(file string) (*Workspace, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if isScenario(data) {
		return loadScenario(file, data)
	}
	var ws Workspace
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&ws); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	ws.File = file
	if want := strings.TrimSuffix(filepath.Base(file), ".yml"); ws.Name != want {
		return nil, fmt.Errorf("%s: name must be %q, the file's name", file, want)
	}
	if err := ws.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &ws, nil
}

func (ws *Workspace) check() error {
	if !nameRE.MatchString(ws.Name) {
		return fmt.Errorf("name %q: use lowercase letters, digits and dashes", ws.Name)
	}
	if len(ws.Members) == 0 {
		return errors.New("no members")
	}
	for name, m := range ws.Members {
		if !nameRE.MatchString(name) || strings.HasPrefix(name, "gw-") || strings.HasPrefix(name, "proxy-") || strings.HasPrefix(name, "holt-") {
			return fmt.Errorf("member %q: use lowercase letters, digits and dashes, not starting gw-, proxy- or holt-", name)
		}
		if _, clash := ws.Services[name]; clash {
			return fmt.Errorf("%q is both a member and a service", name)
		}
		if m.Path == "" {
			return fmt.Errorf("member %s: path is required", name)
		}
		m.Path = expand(m.Path, filepath.Dir(ws.File))
		ws.Members[name] = m
		if m.Compose != nil && m.Compose.Port == 0 {
			return fmt.Errorf("member %s: compose.port is required", name)
		}
		if m.Compose != nil && m.WebPort != "" {
			return fmt.Errorf("member %s: web_port routes to a compose_files port, and compose runs the member itself; drop one", name)
		}
	}
	for i, f := range ws.ComposeFiles {
		f = expand(f, filepath.Dir(ws.File))
		if _, err := os.Stat(f); err != nil {
			return fmt.Errorf("compose_files: %w", err)
		}
		ws.ComposeFiles[i] = f
	}
	for name := range ws.Services {
		if _, err := catalog.Get(name); err != nil {
			return err
		}
	}
	if err := ws.checkNetwork(); err != nil {
		return err
	}
	if lit := ws.Secrets.HasLiterals(); len(lit) > 0 {
		return fmt.Errorf("secret %s holds a literal value; a workspace file is shared, so put it in a member's holt.local.yml", lit[0])
	}
	ws.Secrets = ws.Secrets.Absolute(filepath.Dir(ws.File))
	if err := ws.Secrets.Check(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, s := range ws.Bootstrap {
		if s.Name == "" || s.Run == "" {
			return fmt.Errorf("bootstrap step %d: name and run are required", i+1)
		}
		if seen[s.Name] {
			return fmt.Errorf("bootstrap step %q appears twice", s.Name)
		}
		seen[s.Name] = true
		if _, ok := ws.Members[s.In]; s.In != "" && !ok {
			return fmt.Errorf("bootstrap step %s: no member %q", s.Name, s.In)
		}
	}
	return nil
}

// expand resolves ~ and a path relative to base, the workspace file's
// folder, so a workspace file kept in a repo can name its siblings.
func expand(p, base string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		p = filepath.Join(home, strings.TrimPrefix(p, "~"))
	} else if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	if abs, err := filepath.EvalSymlinks(p); err == nil {
		return abs
	}
	return p
}

// For finds the workspace and its members whose repo is the one at
// commonDir: several when the repo supplies several components. name, from
// holt.yml's workspace key or holt up <scenario>, picks one workspace when
// several match, and "none" turns workspaces off. No match returns nil.
func For(commonDir, name string) (*Workspace, []string, error) {
	if name == "none" {
		return nil, nil, nil
	}
	all, err := All()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var found []*Workspace
	members := map[*Workspace][]string{}
	for _, ws := range all {
		if name != "" && ws.Name != name {
			continue
		}
		for _, mname := range slices.Sorted(maps.Keys(ws.Members)) {
			id, err := gitwt.Identify(ws.Members[mname].Path)
			if err == nil && id.CommonDir == commonDir {
				if members[ws] == nil {
					found = append(found, ws)
				}
				members[ws] = append(members[ws], mname)
			}
		}
	}
	switch {
	case len(found) == 1:
		return found[0], members[found[0]], nil
	case len(found) == 0 && name != "":
		return nil, nil, fmt.Errorf("workspace %q has no member for this repo (workspaces live in %s)", name, Dir())
	case len(found) == 0:
		return nil, nil, nil
	}
	var names []string
	for _, ws := range found {
		names = append(names, ws.Name+" ("+strings.Join(members[ws], ", ")+")")
	}
	return nil, nil, fmt.Errorf("this repo is in several workspaces: %s; name one with workspace: <name> in holt.local.yml, or start an instance already made with holt up --instance <instance>", strings.Join(names, ", "))
}

// Checkout is where a member runs in the variant on branch: a worktree of its
// repo on the same branch when there is one, else its main checkout.
func (ws *Workspace) Checkout(member, branch string) string {
	m := ws.Members[member]
	if list, err := gitwt.Worktrees(m.Path); err == nil {
		for _, wt := range list {
			if wt.Branch == branch {
				return wt.Path
			}
		}
	}
	return m.Path
}

// Host is <member>.<workspace>.localhost for the main variant and
// <member>.<variant>.<workspace>.localhost for others.
func (ws *Workspace) Host(member, variant string) string {
	if variant == "" {
		return member + "." + ws.Name + ".localhost"
	}
	return member + "." + variant + "." + ws.Name + ".localhost"
}

// Finding is one problem holt ws check found in a workspace file.
type Finding struct {
	File, Problem string
}

var memberRef = regexp.MustCompile(`\.Members\.([A-Za-z0-9_-]+)`)

// Check reads every workspace file and reports, without stopping at the
// first: files that do not load, member paths that are no git checkout,
// compose build folders that are missing, and templates that name a
// member the workspace does not have.
func Check() ([]Finding, error) {
	files, err := Files()
	if err != nil {
		return nil, err
	}
	var out []Finding
	for _, f := range files {
		ws, err := Load(f)
		if err != nil {
			out = append(out, Finding{f, err.Error()})
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
			m := ws.Members[name]
			if id, err := gitwt.Identify(m.Path); err != nil || id.Root != m.Path {
				out = append(out, Finding{f, fmt.Sprintf("member %s: %s is no git checkout", name, m.Path)})
				continue
			}
			envs := []map[string]string{m.Env}
			if m.Compose != nil {
				envs = append(envs, m.Compose.Env)
				if fi, err := os.Stat(filepath.Join(m.Path, m.Compose.Build)); err != nil || !fi.IsDir() {
					out = append(out, Finding{f, fmt.Sprintf("member %s: compose build folder %s is missing", name, filepath.Join(m.Path, m.Compose.Build))})
				}
			}
			for _, env := range envs {
				for _, k := range slices.Sorted(maps.Keys(env)) {
					for _, ref := range memberRef.FindAllStringSubmatch(env[k], -1) {
						if _, ok := ws.Members[ref[1]]; !ok {
							out = append(out, Finding{f, fmt.Sprintf("member %s env %s: no member %q", name, k, ref[1])})
						}
					}
				}
			}
		}
	}
	return out, nil
}
