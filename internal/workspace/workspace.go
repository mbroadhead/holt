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
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/dataset"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/secrets"
)

type Workspace struct {
	Name      string                          `yaml:"name"`
	Members   map[string]Member               `yaml:"members"`
	Services  map[string]manifest.ServiceOpts `yaml:"services"`
	Bootstrap []Step                          `yaml:"bootstrap"`
	// Datasets load before bootstrap, once per instance and file.
	Datasets map[string]dataset.Dataset `yaml:"datasets"`
	Network  *Network                   `yaml:"network"`
	Secrets  secrets.Config             `yaml:"secrets"`
	// ComposeFiles run beside the members' own, so a repo needs no
	// infrastructure files; relative to the workspace file, absolute once loaded.
	ComposeFiles []string `yaml:"compose_files"`
	// ComposeProfiles turns on these profiles of the compose files, as a
	// holt.yml's does; holt use picks others for one instance.
	ComposeProfiles []string `yaml:"compose_profiles"`
	// Routes are services of the compose files or catalog that serve HTTP,
	// each routed at <service>.<variant>.<workspace>.localhost, as a
	// holt.yml's routes: are.
	Routes map[string]manifest.RoutePorts `yaml:"routes"`
	// Uses picks an environment of each integration: { billing: sandbox }.
	Uses map[string]string `yaml:"uses"`
	File string            `yaml:"-"`
	// Unbound lists the credentials uses: needs that this developer has no
	// binding for, as "<service> <env> <VAR>": holt up refuses until they are.
	Unbound []string `yaml:"-"`
	// LooksLike is each uses: credential's looks_like, by env var, which
	// holds whichever layer ends up supplying the value.
	LooksLike map[string]string `yaml:"-"`

	// Set for a file from a remote source: the source, its fetched commit,
	// and what holt approve must see again when a pull changes it.
	Source *config.Source `yaml:"-"`
	Commit string         `yaml:"-"`
	Trust  []string       `yaml:"-"`

	// Set for a scenario file.
	Scoped bool   `yaml:"-"` // compose services are named per component
	Wires  []Wire `yaml:"-"`
	Data   Data   `yaml:"-"`
	// Dropped are wires to a component that is off, set by Only.
	Dropped []Wire `yaml:"-"`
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
	// WebSubdomains is web_subdomains of its holt.yml; either turns it on.
	WebSubdomains bool `yaml:"web_subdomains"`
	// The component of the repo it runs; empty: the repo's only one, or the
	// one named after it (Repo, else the member's own name).
	Component string `yaml:"component"`

	Repo  string `yaml:"repo"` // a repos.yml name, in place of path
	URL   string `yaml:"-"`    // where repos.yml says it is cloned from
	Ref   string `yaml:"-"`    // a scenario's default binding to a git ref
	Image string `yaml:"-"`    // a scenario's default binding to an image
	// A scenario component's compose files beside the scenario file, and
	// the outputs they serve, for a repo that holds no holt.yml.
	ComposeFiles []string                    `yaml:"-"`
	Provides     map[string]manifest.Provide `yaml:"-"`
	// What a holt.yml would say, for a repo that carries none: over the
	// repo's own where both speak, link_files added to its.
	Preset    string                      `yaml:"preset"`
	Processes map[string]manifest.Process `yaml:"processes"`
	LinkFiles []string                    `yaml:"link_files"`
	// Scripts are commands holt script runs in the member's checkout, with
	// arguments; one starting with a file beside the workspace file runs it.
	Scripts map[string]string `yaml:"scripts"`
	// ScriptFiles are the files beside the workspace file its ./ scripts
	// run, by script, for trust to pin.
	ScriptFiles map[string]string `yaml:"-"`
	// Manual: a scenario component that only holt up --only starts.
	Manual bool `yaml:"-"`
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
	// After names a dataset: the step runs once per file of it, so a new
	// dump is, say, sanitized again. Implies once.
	After string `yaml:"after"`
}

// Dir is the workspaces folder of holt's config dir.
func Dir() string { return filepath.Join(config.Dir(), "workspaces") }

// Files is every workspace file: Dir's, then those of config.yml's local
// workspace_dirs and scenarios in order (a team repo's, say), then the
// remote ones'. A name already found wins, so a file in Dir overrides a
// shared one of the same name, and a local one a remote one.
func Files() ([]string, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	// Last, what holt run unpacked from images: a person's own file of the same name wins.
	for _, src := range slices.Concat([]config.Source{{Path: Dir()}}, c.Sources(), []config.Source{{Path: filepath.Join(registry.StateDir(), "run")}}) {
		if !usable(src) {
			continue
		}
		files, err := filepath.Glob(filepath.Join(expand(src.Dir(), ""), "*.yml"))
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

// usable reports whether a source's files may be read: a remote one only
// when its clone holds the commit holt ws pull fetched, unedited. Any other
// is skipped with a warning: a repo must not fail for a source it never uses.
// One it is a member of in is refused by For (brokenFor).
func usable(src config.Source) bool {
	if !src.Remote() {
		return true
	}
	if _, _, err := src.Fetched(); err != nil {
		fmt.Fprintf(os.Stderr, "holt: skipping workspace source: %v\n", err)
		return false
	}
	return true
}

// brokenFor is the error of a remote source that is fetched but not usable
// (edited, say) and names the repo at commonDir as a member: that repo must
// not come up without its workspace. Its files are only read, never run.
func brokenFor(commonDir, name string) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	taken := map[string]bool{} // file names an earlier source wins, as in Files
	for _, src := range slices.Concat([]config.Source{{Path: Dir()}}, c.Sources()) {
		files, _ := filepath.Glob(filepath.Join(expand(src.Dir(), ""), "*.yml"))
		var ferr error
		if src.Remote() {
			if _, _, ferr = src.Fetched(); errors.Is(ferr, config.ErrNotFetched) {
				continue
			}
		}
		for _, f := range files {
			base := filepath.Base(f)
			if base == "repos.yml" || taken[base] {
				continue
			}
			if ferr == nil {
				taken[base] = true
				continue
			}
			ws, err := parse(f)
			if err != nil || name != "" && ws.Name != name {
				continue // edited past reading, nothing says this repo is in it; or not the workspace asked for
			}
			if len(membersFor(ws, commonDir)) > 0 {
				return fmt.Errorf("workspace %s, which this repo is in: %w", ws.Name, ferr)
			}
		}
	}
	return nil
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
	ws, err := parse(file)
	if err != nil {
		return nil, err
	}
	if src := remoteOf(file); src != nil {
		if ws.Commit, _, err = src.Fetched(); err != nil {
			return nil, err
		}
		ws.Source = src
		if ws.Trust, err = trust(ws); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	return ws, nil
}

// parse reads one workspace file without checking the source it is in.
func parse(file string) (*Workspace, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if isScenario(data) {
		return loadScenario(file, data)
	}
	return loadWorkspace(file, data)
}

// remoteOf is the remote source a file or folder is in, nil for a local one.
func remoteOf(path string) *config.Source {
	c, err := config.Load()
	if err != nil {
		return nil
	}
	path = expand(path, "")
	for _, s := range c.Sources() {
		if dir := expand(s.Dir(), ""); s.Remote() && (path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))) {
			return &s
		}
	}
	return nil
}

// CheckoutVar is the variable compose files read a member's checkout from:
// HOLT_CHECKOUT_ and the member's name, upper case, dashes as underscores.
func CheckoutVar(member string) string {
	return "HOLT_CHECKOUT_" + strings.ToUpper(strings.ReplaceAll(member, "-", "_"))
}

// sourcesDirs is where holt clones remote sources: this setup's, and every
// setup's beside it or in the default state folder.
func sourcesDirs() []string {
	home, _ := os.UserHomeDir()
	dirs := []string{config.SourcesDir()}
	for _, base := range []string{filepath.Dir(registry.StateDir()), filepath.Join(home, ".local", "state")} {
		found, _ := filepath.Glob(filepath.Join(base, "holt*", "sources"))
		dirs = append(dirs, found...)
	}
	return dirs
}

// within reports whether p is dir or inside it as the file system sees it,
// through symlinks and case-insensitive names. A dir that does not exist
// holds nothing.
func within(p, dir string) bool {
	d, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for {
		if s, err := os.Stat(p); err == nil && os.SameFile(s, d) {
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// besideFile is a script's command with its first word, when that starts
// ./, made the absolute path of that file in dir (the workspace file's
// folder), single-quoted; any other command as it is, run from the checkout.
// The file must be a regular file inside dir, reached through no symlink, so
// the git blob trust pins is what runs.
func besideFile(cmd, dir string) (string, string, error) {
	cmd = strings.TrimLeftFunc(cmd, unicode.IsSpace)
	first, rest := cmd, ""
	if i := strings.IndexFunc(cmd, unicode.IsSpace); i >= 0 {
		first, rest = cmd[:i], cmd[i:] // rest keeps the space, or the newline of a multi-line script
	}
	rel, ok := strings.CutPrefix(first, "./")
	if !ok {
		return cmd, "", nil
	}
	if !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("%s leaves the workspace file's folder", first)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", err
	}
	p := filepath.Join(root, rel)
	if real, err := filepath.EvalSymlinks(p); err != nil {
		return "", "", fmt.Errorf("%s: no such file beside the workspace file", first)
	} else if real != p {
		return "", "", fmt.Errorf("%s is or passes through a symlink; name the file itself", first)
	}
	if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("%s is no regular file", first)
	}
	if strings.Contains(p, "'") {
		return "", "", fmt.Errorf("%s: a path with ' in it", p)
	}
	return "'" + p + "'" + strings.TrimRightFunc(rest, unicode.IsSpace), p, nil
}

// relative reports whether p is neither absolute nor ~/....
func relative(p string) bool {
	return !filepath.IsAbs(p) && p != "~" && !strings.HasPrefix(p, "~/")
}

// trust is what a remote workspace runs on this machine beyond its grants:
// each bootstrap command, each member's env: entries, and each compose file's folder (its Dockerfiles
// and build contexts beside it) by git tree. Pulling a change to any of them
// asks holt approve again; a pull that changes none asks nothing.
func trust(ws *Workspace) ([]string, error) {
	var t []string
	// in and key are named only when set, so a line without them reads as before.
	for _, s := range ws.Bootstrap {
		t = append(t, fmt.Sprintf("bootstrap %s runs %s", s.Name, s.Run)+inMember(s.In)+doneWhen(s.DoneWhen))
	}
	// Which code a component runs: another ref of its repo, or an image.
	for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
		if m := ws.Members[name]; m.Ref != "" {
			t = append(t, fmt.Sprintf("component %s runs %s at ref %s", name, m.Repo, m.Ref))
		} else if m.Image != "" {
			t = append(t, fmt.Sprintf("component %s runs image %s", name, m.Image))
		}
	}
	// Commands holt start runs on the host, in the member's checkout.
	for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
		procs := ws.Members[name].Processes
		for _, p := range slices.Sorted(maps.Keys(procs)) {
			t = append(t, fmt.Sprintf("member %s process %s runs %s", name, p, procs[p].Cmd))
		}
	}
	// Any variable may run code: BASH_ENV, NODE_OPTIONS, a PATH. Quoted, so a value cannot pass for another line.
	for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
		m := ws.Members[name]
		for _, k := range slices.Sorted(maps.Keys(m.Env)) {
			t = append(t, fmt.Sprintf("member %s env %s is %q", name, k, m.Env[k]))
		}
		if m.Compose != nil {
			for _, k := range slices.Sorted(maps.Keys(m.Compose.Env)) {
				t = append(t, fmt.Sprintf("member %s container env %s is %q", name, k, m.Compose.Env[k]))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ws.Datasets)) {
		d := ws.Datasets[name]
		line := fmt.Sprintf("dataset %s from %s runs %s in service %q", name, d.URL, d.Run, d.Service) + inMember(d.In)
		if d.SHA256 != "" { // what the command is fed
			line += ", file sha256 " + d.SHA256
		}
		if d.Key != "" {
			line += ", decrypted with " + d.Key
		}
		t = append(t, line+doneWhen(d.DoneWhen))
	}
	root := expand(ws.Source.Dir(), "")
	// object is a path's git object at HEAD; "" for one outside the clone.
	object := func(p string) (rel, obj string, err error) {
		rel, err = filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", "", nil
		}
		rel = filepath.ToSlash(rel)
		spec := "HEAD:" + rel
		if rel == "." {
			spec = "HEAD:" // the root tree
		}
		out, err := exec.Command("git", "-C", root, "rev-parse", spec).Output()
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", rel, err)
		}
		return rel, strings.TrimSpace(string(out)), nil
	}
	for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
		scripts := ws.Members[name].Scripts
		for _, s := range slices.Sorted(maps.Keys(scripts)) {
			line := fmt.Sprintf("member %s script %s runs %s", name, s, scripts[s])
			// A file of the source it runs, with what sits beside it (helpers
			// it sources): a pull changing any of it asks again.
			if f := ws.Members[name].ScriptFiles[s]; f != "" {
				// Only the folder needs git: a file not committed yet is this machine's own edit.
				_, tree, err := object(filepath.Dir(f))
				if err != nil {
					return nil, fmt.Errorf("member %s script %s: %s is not committed in the workspace source; commit it, then approve: %w", name, s, filepath.Dir(f), err)
				}
				if tree == "" {
					return nil, fmt.Errorf("member %s script %s: %s is outside the source, so no approval could pin it", name, s, f)
				}
				rel, _ := filepath.Rel(root, f)
				rel = filepath.ToSlash(rel)
				line = fmt.Sprintf("member %s script %s runs %s, its folder at tree %.12s", name, s, rel+strings.TrimPrefix(scripts[s], "'"+f+"'"), tree)
			}
			t = append(t, line)
		}
	}
	members := map[string]string{} // what holt sets each member's HOLT_CHECKOUT_ to
	for name, m := range ws.Members {
		members[CheckoutVar(name)] = m.Path
	}
	// Each set is one -f list: the workspace's, then each scenario component's.
	sets := [][]string{ws.ComposeFiles}
	for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
		sets = append(sets, ws.Members[name].ComposeFiles)
	}
	for _, set := range sets {
		lines, err := trustCompose(ws, set, root, object, members)
		if err != nil {
			return nil, err
		}
		t = append(t, lines...)
	}
	return t, nil
}

// trustCompose is trust's lines for one set of compose files.
func trustCompose(ws *Workspace, set []string, root string, object func(string) (string, string, error), members map[string]string) ([]string, error) {
	var t []string
	for _, f := range set {
		fdir := expand(filepath.Dir(f), "")
		_, obj, err := object(fdir)
		if err != nil {
			return nil, fmt.Errorf("compose_files %s: %w", f, err)
		}
		if obj == "" {
			t = append(t, "compose "+f) // outside the source: a path on this machine
			continue
		}
		name, _ := filepath.Rel(root, f)
		name = filepath.ToSlash(name)
		t = append(t, fmt.Sprintf("compose %s, its folder at tree %.12s", name, obj))
		// Code it builds from outside that folder: a pull changing it asks again too.
		// The files are one -f set: compose resolves every one's paths from the first's folder.
		paths, dynamic := buildPaths(f, expand(filepath.Dir(set[0]), ""), filepath.Dir(ws.File), members)
		if dynamic {
			_, obj, err := object(root)
			if err != nil {
				return nil, err
			}
			t = append(t, fmt.Sprintf("compose %s builds from a path set at run time, so the whole source at tree %.12s", name, obj))
		}
		var extra []string
		for _, p := range paths {
			if remote(p) {
				extra = append(extra, fmt.Sprintf("compose %s builds from %s", name, p))
				continue
			}
			if p == fdir || strings.HasPrefix(p, fdir+string(filepath.Separator)) {
				continue // in the folder's tree already
			}
			rel, obj, err := object(p)
			// Not committed at HEAD (gitignored, generated): named by path, as one outside the clone.
			if err != nil || obj == "" {
				extra = append(extra, fmt.Sprintf("compose %s builds from %s", name, p))
			} else {
				extra = append(extra, fmt.Sprintf("compose %s builds from %s at %.12s", name, rel, obj))
			}
		}
		slices.Sort(extra)
		t = append(t, slices.Compact(extra)...)
	}
	return t, nil
}

// doneWhen is a step's done_when as part of its grant; empty without one, so
// a grant approved before holt read done_when stays approved.
// inMember names the member whose checkout a command runs in, when not the
// one holt up ran in.
func inMember(member string) string {
	if member == "" {
		return ""
	}
	return fmt.Sprintf(" in member %s's checkout", member)
}

func doneWhen(test string) string {
	if test == "" {
		return ""
	}
	return ", done when " + test
}

func loadWorkspace(file string, data []byte) (*Workspace, error) {
	var ws Workspace
	var head struct {
		Include any `yaml:"include"`
	}
	if yaml.Unmarshal(data, &head); head.Include != nil {
		doc, err := included(file, data, map[string]bool{file: true})
		if err != nil {
			return nil, err
		}
		if data, err = yaml.Marshal(doc); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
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

// included is a workspace file's YAML over that of each workspace file its
// include: names, in order: maps merge key by key, lists append (the
// included file's items first, a repeat dropped), and any other value is
// the including file's. An included file is a workspace file of the same
// folder, so relative paths mean the same in both.
func included(file string, data []byte, stack map[string]bool) (map[string]any, error) {
	var top asWritten
	if err := yaml.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	doc, _ := top.v.(map[string]any)
	if doc == nil && top.v != nil { // nil: an empty file
		return nil, fmt.Errorf("%s: want a map of workspace keys", file)
	}
	names, ok := doc["include"].([]any)
	if _, has := doc["include"]; has && !ok {
		return nil, fmt.Errorf("%s: include: want a list of workspace files, such as [base.yml]", file)
	}
	delete(doc, "include")
	out := map[string]any{}
	for _, n := range names {
		name := ""
		if s, ok := n.(*yaml.Node); ok {
			name = s.Value
		}
		if name == "" || name != filepath.Base(name) || !strings.HasSuffix(name, ".yml") {
			return nil, fmt.Errorf("%s: include %q: want the name of a workspace file in this folder, such as base.yml", file, name)
		}
		f := filepath.Join(filepath.Dir(file), name)
		if stack[f] {
			return nil, fmt.Errorf("%s: include %s: it includes this file", file, name)
		}
		sub, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("%s: include: %w", file, err)
		}
		if isScenario(sub) {
			return nil, fmt.Errorf("%s: include %s: a scenario cannot be included", file, name)
		}
		stack[f] = true
		part, err := included(f, sub, stack)
		delete(stack, f)
		if err != nil {
			return nil, err
		}
		out = mergedDoc(out, part)
	}
	return mergedDoc(out, doc), nil
}

// mergedDoc is merged, except that a routes: entry of over replaces the
// same service's of under: its first port is the one that gets the
// service's own hostname, so its list is not to be added to.
func mergedDoc(under, over map[string]any) map[string]any {
	out := merged(under, over).(map[string]any)
	if r, ok := over["routes"].(map[string]any); ok {
		routes, _ := under["routes"].(map[string]any)
		routes = maps.Clone(routes)
		if routes == nil {
			routes = map[string]any{}
		}
		maps.Copy(routes, r)
		out["routes"] = routes
	}
	return out
}

// asWritten is a YAML value of map[string]any and []any whose scalars stay
// nodes, with the text of the file: as Go values, 1.10 would come back as
// 1.1 and 0755 as 493.
type asWritten struct{ v any }

func (a *asWritten) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.MappingNode:
		var m map[string]asWritten
		if err := n.Decode(&m); err != nil {
			return err
		}
		out := map[string]any{}
		for k, x := range m {
			out[k] = x.v
		}
		a.v = out
	case yaml.SequenceNode:
		var l []asWritten
		if err := n.Decode(&l); err != nil {
			return err
		}
		out := []any{}
		for _, x := range l {
			out = append(out, x.v)
		}
		a.v = out
	default:
		s := &yaml.Node{Kind: yaml.ScalarNode, Tag: n.ShortTag(), Value: n.Value}
		if strings.Contains(n.Value, "\n") {
			s.Style = yaml.DoubleQuotedStyle // yaml.v3 writes a block that starts blank or indented wrongly
		}
		a.v = s
	}
	return nil
}

// merged is over on top of under, as included says.
func merged(under, over any) any {
	switch o := over.(type) {
	case map[string]any:
		u, ok := under.(map[string]any)
		if !ok {
			return o
		}
		out := maps.Clone(u)
		for k, v := range o {
			out[k] = merged(u[k], v)
		}
		return out
	case []any:
		u, ok := under.([]any)
		if !ok {
			return o
		}
		out := slices.Clone(u)
		for _, v := range o {
			if !slices.ContainsFunc(out, func(x any) bool { return reflect.DeepEqual(x, v) }) {
				out = append(out, v)
			}
		}
		return out
	}
	return over
}

func (ws *Workspace) check() error {
	if !nameRE.MatchString(ws.Name) {
		return fmt.Errorf("name %q: use lowercase letters, digits and dashes", ws.Name)
	}
	if len(ws.Members) == 0 {
		return errors.New("no members")
	}
	var repos map[string]Repo // read once, if a member names one
	inSource := remoteOf(ws.File) != nil
	for name, m := range ws.Members {
		if !nameRE.MatchString(name) || strings.HasPrefix(name, "gw-") || strings.HasPrefix(name, "proxy-") || strings.HasPrefix(name, "holt-") {
			return fmt.Errorf("member %q: use lowercase letters, digits and dashes, not starting gw-, proxy- or holt-", name)
		}
		if _, clash := ws.Services[name]; clash {
			return fmt.Errorf("%q is both a member and a service", name)
		}
		switch {
		case ws.Scoped: // a scenario's components got their paths from repos.yml
		case m.Repo != "" && m.Path != "":
			return fmt.Errorf("member %s: path and repo say the same thing; keep one", name)
		case m.Repo != "":
			if repos == nil {
				var err error
				if repos, err = Repos(filepath.Dir(ws.File)); err != nil {
					return err
				}
			}
			r, ok := repos[m.Repo]
			if !ok {
				return fmt.Errorf("member %s: no repo %q in %s", name, m.Repo, filepath.Join(filepath.Dir(ws.File), "repos.yml"))
			}
			m.Path, m.URL = r.Path, r.URL
		case m.Path == "":
			return fmt.Errorf("member %s: path or repo is required", name)
		case relative(m.Path) && inSource:
			return fmt.Errorf("member %s: path %q would be inside holt's clone of the source; use repo: with a repos.yml entry, ~/... or an absolute path", name, m.Path)
		}
		m.Path = expand(m.Path, filepath.Dir(ws.File))
		// A source's compose files read HOLT_CHECKOUT_<MEMBER> paths unapproved, as a member's own code.
		// A local file's compose files are the person's own, so its members may be anywhere.
		for _, d := range sourcesDirs() {
			if inSource && (within(m.Path, d) || within(d, m.Path)) {
				return fmt.Errorf("member %s: path %s is inside or holds holt's clones of remote sources at %s; check the repo out elsewhere", name, m.Path, d)
			}
		}
		for s, c := range m.Scripts {
			if !nameRE.MatchString(s) {
				return fmt.Errorf("member %s script %q: use lowercase letters, digits and dashes", name, s)
			}
			if strings.TrimSpace(c) == "" {
				return fmt.Errorf("member %s script %s has no command", name, s)
			}
			cmd, file, err := besideFile(c, filepath.Dir(ws.File))
			if err != nil {
				return fmt.Errorf("member %s script %s: %w", name, s, err)
			}
			m.Scripts[s] = cmd
			if file != "" {
				if m.ScriptFiles == nil {
					m.ScriptFiles = map[string]string{}
				}
				m.ScriptFiles[s] = file
			}
		}
		ws.Members[name] = m
		if m.Compose != nil && m.Compose.Port == 0 {
			return fmt.Errorf("member %s: compose.port is required", name)
		}
		if m.Compose != nil && m.WebPort != "" {
			return fmt.Errorf("member %s: web_port routes to a compose_files port, and compose runs the member itself; drop one", name)
		}
	}
	for svc, ports := range ws.Routes {
		if len(ports) == 0 { // routes: { mailpit: } never reaches UnmarshalYAML
			return fmt.Errorf("routes: %s names no container port, as mailpit: 8025 does", svc)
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
	if err := ws.applyUses(); err != nil {
		return err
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
		if _, ok := ws.Datasets[s.After]; s.After != "" && !ok {
			return fmt.Errorf("bootstrap step %s: after names no dataset %q", s.Name, s.After)
		}
		if s.After != "" && s.Once {
			return fmt.Errorf("bootstrap step %s: after already runs it once per file of %s; drop once", s.Name, s.After)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ws.Datasets)) {
		d := ws.Datasets[name]
		if err := d.Check(name); err != nil {
			return err
		}
		if _, ok := ws.Members[d.In]; d.In != "" && !ok {
			return fmt.Errorf("dataset %s: no member %q", name, d.In)
		}
		if _, ok := ws.Secrets.Values[d.Key]; d.Key != "" && !ok {
			return fmt.Errorf("dataset %s: key %s is not in secrets.values", name, d.Key)
		}
		if !dataset.Remote(d.URL) {
			d.URL = expand(d.URL, filepath.Dir(ws.File))
			ws.Datasets[name] = d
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
		if m := membersFor(ws, commonDir); len(m) > 0 {
			found = append(found, ws)
			members[ws] = m
		}
	}
	// Even when another source's file was found: it may be one the broken source's shadowed.
	if err := brokenFor(commonDir, name); err != nil {
		return nil, nil, err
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
	return nil, nil, fmt.Errorf("%w: %s; name one with holt up <name>, or with workspace: <name> in holt.local.yml, or start an instance already made with holt up --instance <instance>", ErrSeveral, strings.Join(names, ", "))
}

// ErrSeveral is For's error for a repo in several workspaces with none named.
var ErrSeveral = errors.New("this repo is in several workspaces")

// membersFor names ws's members whose repo is the one at commonDir.
func membersFor(ws *Workspace, commonDir string) []string {
	var out []string
	for _, mname := range slices.Sorted(maps.Keys(ws.Members)) {
		if id, err := gitwt.Identify(ws.Members[mname].Path); err == nil && id.CommonDir == commonDir {
			out = append(out, mname)
		}
	}
	return out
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
				p := fmt.Sprintf("member %s: %s is no git checkout", name, m.Path)
				if _, err := os.Stat(m.Path); m.URL != "" && errors.Is(err, fs.ErrNotExist) {
					p += fmt.Sprintf("; clone it: git clone %s %s", m.URL, m.Path) // never silently
				}
				out = append(out, Finding{f, p})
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
