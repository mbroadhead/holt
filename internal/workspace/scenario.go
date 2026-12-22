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
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/dataset"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/secrets"
)

// A scenario file is holt 2's form of a workspace: it picks components of
// repos (from: <repo>[/<component>]), wires one's needs to another's
// outputs, and sets the network policy and the data class. It loads into a
// Workspace whose members are the components, with Scoped set: each
// component's compose services keep names of their own.

type scenarioFile struct {
	Scenario   string                          `yaml:"scenario"`
	Components map[string]scenarioComponent    `yaml:"components"`
	Wire       map[string]string               `yaml:"wire"`
	Network    *scenarioNetwork                `yaml:"network"`
	Services   map[string]manifest.ServiceOpts `yaml:"services"`
	Bootstrap  []Step                          `yaml:"bootstrap"`
	Datasets   map[string]dataset.Dataset      `yaml:"datasets"` // as a workspace's; service: is <component>--<service>
	Data       Data                            `yaml:"data"`
	Secrets    secrets.Config                  `yaml:"secrets"`
	Uses       map[string]string               `yaml:"uses"`
}

type scenarioComponent struct {
	From    string            `yaml:"from"`  // <repo>[/<component>], a repo of repos.yml
	Ref     string            `yaml:"ref"`   // default binding: this git ref, in a worktree holt owns
	Image   string            `yaml:"image"` // default binding: this prebuilt image
	Env     map[string]string `yaml:"env"`
	Compose *App              `yaml:"compose"` // built from a Dockerfile in its checkout and run by compose
	// ComposeFiles are compose files relative to the scenario file, run as
	// the component's own, so its repo needs no holt.yml; Provides names
	// the outputs they serve, as a holt.yml's provides: does.
	ComposeFiles []string                    `yaml:"compose_files"`
	Provides     map[string]manifest.Provide `yaml:"provides"`
	// As a workspace member's: what a holt.yml would say.
	Preset    string                      `yaml:"preset"`
	Processes map[string]manifest.Process `yaml:"processes"`
	LinkFiles []string                    `yaml:"link_files"`
	Scripts   map[string]string           `yaml:"scripts"`
	// Start is auto (the default): holt up starts it; or manual: only
	// holt up --only <component> does.
	Start string `yaml:"start"`
}

// Data is a scenario's data policy.
type Data struct {
	Class string `yaml:"class"` // production: see holt data
}

// scenarioNetwork is sealed, open, or a policy as a workspace writes it.
type scenarioNetwork struct{ Network }

func (n *scenarioNetwork) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		switch node.Value {
		case "sealed":
			n.Default.Egress = Egress{Mode: "deny"}
		case "open":
			n.Default.Egress = Egress{Mode: "open"}
		case "capture":
			n.Default.Egress, n.Capture = Egress{Mode: "deny"}, &Capture{}
		default:
			return fmt.Errorf("line %d: network %q: use sealed, open, capture or { default: …, egress: … }", node.Line, node.Value)
		}
		return nil
	}
	return node.Decode(&n.Network)
}

// Wire is one input of a component fed by another's output.
type Wire struct {
	Consumer, Need, Provider, Output string
}

// Repo is a repos.yml entry: where a repo is cloned from and checked out.
type Repo struct {
	URL  string `yaml:"url"`
	Path string `yaml:"path"`
}

// isScenario reports whether data is a scenario file rather than a workspace file.
func isScenario(data []byte) bool {
	var peek struct {
		Scenario string `yaml:"scenario"`
	}
	return yaml.Unmarshal(data, &peek) == nil && peek.Scenario != ""
}

// Repos reads repos.yml in dir; a missing file is none.
func Repos(dir string) (map[string]Repo, error) {
	file := filepath.Join(dir, "repos.yml")
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Repo{}, nil
	}
	if err != nil {
		return nil, err
	}
	repos := map[string]Repo{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&repos); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	remote := remoteOf(dir) != nil
	for name, r := range repos {
		if p := cfg.RepoPath(name); p != "" {
			r.Path = p // this machine's own checkout, from config.yml's repos:
		}
		if r.Path == "" {
			r.Path = filepath.Join("~", "src", name)
		}
		if remote && relative(r.Path) {
			return nil, fmt.Errorf("%s: repo %s: path %q would be inside holt's clone of the source; use ~/... or an absolute path, or set repos.%s.path in config.yml", file, name, r.Path, name)
		}
		r.Path = expand(r.Path, dir)
		repos[name] = r
	}
	return repos, nil
}

var (
	wireEnd    = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*)\.([A-Za-z_][A-Za-z0-9_]*)$`)
	wireOutput = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*)\.([a-z0-9][a-z0-9_-]*)$`)
)

func loadScenario(file string, data []byte) (*Workspace, error) {
	var sf scenarioFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&sf); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if want := strings.TrimSuffix(filepath.Base(file), ".yml"); sf.Scenario != want {
		return nil, fmt.Errorf("%s: scenario must be %q, the file's name", file, want)
	}
	repos, err := Repos(filepath.Dir(file))
	if err != nil {
		return nil, err
	}
	ws := &Workspace{Name: sf.Scenario, Members: map[string]Member{}, Services: sf.Services, Bootstrap: sf.Bootstrap, Datasets: sf.Datasets,
		Secrets: sf.Secrets, File: file, Scoped: true, Data: sf.Data, Uses: sf.Uses}
	if sf.Network != nil {
		nw := sf.Network.Network
		if len(nw.Links) > 0 {
			return nil, fmt.Errorf("%s: a scenario's wires are its links; drop network.links", file)
		}
		ws.Network = &nw
	}
	for name, c := range sf.Components {
		repo, comp, _ := strings.Cut(c.From, "/")
		if repo == "" {
			return nil, fmt.Errorf("%s: component %s: from is required, as <repo> or <repo>/<component>", file, name)
		}
		r, ok := repos[repo]
		if !ok {
			return nil, fmt.Errorf("%s: component %s: no repo %q in %s", file, name, repo, filepath.Join(filepath.Dir(file), "repos.yml"))
		}
		if err := gitwt.CheckRef(c.Ref); err != nil {
			return nil, fmt.Errorf("%s: component %s: %w", file, name, err)
		}
		if c.Ref != "" && c.Image != "" {
			return nil, fmt.Errorf("%s: component %s: ref and image are two bindings; pick one", file, name)
		}
		if c.Compose != nil && len(c.ComposeFiles) > 0 {
			return nil, fmt.Errorf("%s: component %s: compose builds one container and compose_files brings its own; keep one", file, name)
		}
		switch c.Start {
		case "", "auto", "manual":
		default:
			return nil, fmt.Errorf("%s: component %s: start %q: use auto or manual", file, name, c.Start)
		}
		var files []string
		for _, f := range c.ComposeFiles {
			f = expand(f, filepath.Dir(file))
			if _, err := os.Stat(f); err != nil {
				return nil, fmt.Errorf("%s: component %s: compose_files: %w", file, name, err)
			}
			files = append(files, f)
		}
		ws.Members[name] = Member{Path: r.Path, Env: c.Env, Compose: c.Compose, Repo: repo, Component: comp, Ref: c.Ref, Image: c.Image, URL: r.URL, Preset: c.Preset, Processes: c.Processes, LinkFiles: c.LinkFiles, Scripts: c.Scripts,
			ComposeFiles: files, Provides: c.Provides, Manual: c.Start == "manual"}
	}
	for _, k := range slices.Sorted(maps.Keys(sf.Wire)) {
		cm, pm := wireEnd.FindStringSubmatch(k), wireOutput.FindStringSubmatch(sf.Wire[k])
		if cm == nil || pm == nil {
			return nil, fmt.Errorf("%s: wire %s: %s: write <component>.<NEED>: <component>.<output>", file, k, sf.Wire[k])
		}
		w := Wire{Consumer: cm[1], Need: cm[2], Provider: pm[1], Output: pm[2]}
		for _, end := range []string{w.Consumer, w.Provider} {
			if _, ok := ws.Members[end]; !ok {
				return nil, fmt.Errorf("%s: wire %s: %s: no component %q", file, k, sf.Wire[k], end)
			}
		}
		if w.Consumer == w.Provider {
			return nil, fmt.Errorf("%s: wire %s: a component needs no wire to itself", file, k)
		}
		ws.Wires = append(ws.Wires, w)
	}
	if ws.Data.Class != "" && ws.Data.Class != "production" {
		return nil, fmt.Errorf("%s: data class %q: the only class is production", file, ws.Data.Class)
	}
	if err := ws.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return ws, nil
}

// Sealed reports whether no container of the scenario has egress unless
// its component is named open or given an allow list.
func (ws *Workspace) Sealed() bool {
	return ws.Network != nil && ws.Network.Default.Egress.Mode == "deny"
}

// Only is the scenario with just the components on: its members, and the
// wires, datasets, bootstrap steps and egress of components that are off
// left out. A wire from a component that is on to one that is off goes to
// Dropped, for the error that names it.
func (ws *Workspace) Only(on map[string]bool) *Workspace {
	out := *ws
	out.Members, out.Datasets, out.Bootstrap, out.Wires, out.Dropped = map[string]Member{}, map[string]dataset.Dataset{}, nil, nil, nil
	for name, m := range ws.Members {
		if on[name] {
			out.Members[name] = m
		}
	}
	for _, w := range ws.Wires {
		switch {
		case !on[w.Consumer]:
		case !on[w.Provider]:
			out.Dropped = append(out.Dropped, w)
		default:
			out.Wires = append(out.Wires, w)
		}
	}
	offData := map[string]bool{}
	for name, d := range ws.Datasets {
		comp, _, scoped := strings.Cut(d.Service, "--")
		if d.In != "" && !on[d.In] || scoped && !on[comp] {
			offData[name] = true
			continue
		}
		out.Datasets[name] = d
	}
	for _, s := range ws.Bootstrap {
		if s.In != "" && !on[s.In] || offData[s.After] {
			continue
		}
		out.Bootstrap = append(out.Bootstrap, s)
	}
	if ws.Network != nil {
		nw := *ws.Network
		nw.Egress = map[string]Egress{}
		for name, e := range ws.Network.Egress {
			if _, comp := ws.Members[name]; !comp || on[name] {
				nw.Egress[name] = e // a catalog service's, or an on component's
			}
		}
		// Containers of a component that is off, <component>--<service> or its own compose: one, are not there to answer.
		offContainer := func(c string) bool {
			comp, _, scoped := strings.Cut(c, "--")
			_, own := ws.Members[c]
			return (scoped || own) && !on[comp]
		}
		nw.Intercept = maps.Clone(ws.Network.Intercept)
		maps.DeleteFunc(nw.Intercept, func(_ string, i Intercept) bool { return offContainer(i.To) })
		nw.CABundle = maps.Clone(ws.Network.CABundle)
		maps.DeleteFunc(nw.CABundle, func(c string, _ bool) bool { return offContainer(c) })
		out.Network = &nw
	}
	return &out
}

// DatasetKeys are the secrets its datasets decrypt with: holt's own, for
// loading them, never a container's or a process's.
func (ws *Workspace) DatasetKeys() map[string]bool {
	keys := map[string]bool{}
	for _, d := range ws.Datasets {
		if d.Key != "" {
			keys[d.Key] = true
		}
	}
	return keys
}
