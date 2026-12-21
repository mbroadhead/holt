// Package recipe carries a server's holt.yml and compose files inside its
// image, as a label: holt push packs what holt up runs for a checkout, and holt run
// unpacks a pulled image's, or a stack of them, as a workspace holt up can run.
package recipe

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
)

// Label is the image label that holds an encoded Recipe.
const Label = "dev.holt.recipe"

// Recipe is a server as its author's machine runs it, or a stack: a list of
// servers' images.
type Recipe struct {
	Files map[string]string `json:"files,omitempty"` // holt.yml and its compose_files, by path
	// Egress is, per compose service, the hosts it may reach; "*" is any, and
	// a service left out reaches none.
	Egress map[string][]string `json:"egress,omitempty"`
	Source string              `json:"source,omitempty"` // the repo it was built from, for holt edit
	Stack  []string            `json:"stack,omitempty"`  // a stack's servers; it has no files of its own
}

// Encode is the recipe as a label value: base64, so compose interpolates
// nothing in it.
func (r Recipe) Encode() string {
	data, _ := json.Marshal(r)
	return base64.StdEncoding.EncodeToString(data)
}

// Decode reads a label value.
func Decode(label string) (Recipe, error) {
	var r Recipe
	data, err := base64.StdEncoding.DecodeString(label)
	if err == nil {
		err = json.Unmarshal(data, &r)
	}
	if err != nil {
		return r, fmt.Errorf("the image's %s label is not a recipe: %w", Label, err)
	}
	return r, nil
}

// Pack makes a recipe of what holt up would run for a checkout, wherever it
// is written down: holt holds holt.yml's keys as the checkout's own file or
// its workspace's give them, and files are the compose files, anywhere on
// disk. It refuses what Unpack would, so an author learns at push what
// nobody could run. builder is the one service that builds, whose image
// carries the recipe.
func Pack(holt map[string]any, files []string) (r Recipe, builder string, err error) {
	if len(files) == 0 {
		return r, "", errors.New("no compose files: a recipe is a server that runs in a container")
	}
	r.Files = map[string]string{}
	var names []string
	for i, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return r, "", fmt.Errorf("compose_files: %w", err)
		}
		// A name of the recipe's own: nothing in a recipe's compose file is a
		// path beside it, once build is gone.
		name := fmt.Sprintf("%d-%s", i, filepath.Base(f))
		names = append(names, name)
		r.Files[name] = string(data)
	}
	doc := maps.Clone(holt)
	doc["compose_files"] = names
	data, err := yaml.Marshal(doc)
	if err != nil {
		return r, "", err
	}
	r.Files["holt.yml"] = string(data)
	_, builders, _, err := r.render("-", "none")
	if err != nil {
		return r, "", err
	}
	if len(builders) != 1 {
		return r, "", fmt.Errorf("a recipe's image is built by one compose service with build:, and these files have %d", len(builders))
	}
	return r, builders[0], nil
}

// Repo is an image's name without its tag or digest, checked to be a path
// inside a folder.
func Repo(image string) (string, error) {
	name, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("%q is not an image name such as ghcr.io/acme/api:1.4", image)
	}
	return name, nil
}

// Root is where holt run keeps what it unpacked: <name>.yml, a workspace
// file holt writes, and <name>/, its members' folders.
func Root() string { return filepath.Join(registry.StateDir(), "run") }

// Member is one server of a stack on this machine.
type Member struct {
	Image  string `json:"image"`            // as holt run pinned it
	Source string `json:"source,omitempty"` // its repo
	Recipe Recipe `json:"-"`
}

// Stack is what holt run recorded of an image it unpacked.
type Stack struct {
	Repo    string            `json:"repo"` // the image's name: another image of the same last name is refused
	Members map[string]Member `json:"members"`
}

// ReadStack reads a stack holt run unpacked, by its name.
func ReadStack(name string) (Stack, error) {
	var st Stack
	if !filepath.IsLocal(name) {
		return st, fmt.Errorf("no stack %q", name)
	}
	data, err := os.ReadFile(filepath.Join(Root(), name, "stack.json"))
	if err != nil {
		return st, fmt.Errorf("no stack %q: holt run <image> makes one: %w", name, err)
	}
	return st, json.Unmarshal(data, &st)
}

// Install unpacks image's servers as a workspace of holt's own, named as,
// else after the image: a member per server, each in a git repo of its own so holt up
// takes it for a checkout, with the service that built bound to its image.
// The workspace has a network policy: a container reaches the others of the
// stack and the hosts its recipe names, nothing else. dir is a member's
// folder, to run holt up in.
func Install(image, as string, servers []Member) (name, dir string, err error) {
	repo, err := Repo(image)
	if err != nil {
		return "", "", err
	}
	if name = as; name == "" {
		name = gitwt.Slug(filepath.Base(repo))
	}
	if name == "" || name != gitwt.Slug(name) {
		return "", "", fmt.Errorf("instance name %q: use lowercase letters, digits and dashes", name)
	}
	root := filepath.Join(Root(), name)
	if st, err := ReadStack(name); err == nil && st.Repo != repo {
		return "", "", fmt.Errorf("%s is already the instance of %s: give this one another with --name, or holt destroy --instance %s and remove %s", name, st.Repo, name, root)
	}
	type rendered struct {
		files    map[string][]byte
		services []string
	}
	out := map[string]rendered{}
	st := Stack{Repo: repo, Members: map[string]Member{}}
	taken := map[string]bool{}
	for _, sv := range servers {
		files, _, services, err := sv.Recipe.render(sv.Image, name)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", sv.Image, err)
		}
		for _, s := range services {
			taken[s] = true
		}
		r, err := Repo(sv.Image)
		if err != nil {
			return "", "", err
		}
		member := gitwt.Slug(filepath.Base(r))
		if _, dup := out[member]; dup || member == "" {
			return "", "", fmt.Errorf("%s: two servers of the stack are named %q", sv.Image, member)
		}
		out[member], st.Members[member] = rendered{files, services}, sv
	}
	members, egress := map[string]any{}, map[string]any{}
	for _, member := range slices.Sorted(maps.Keys(out)) {
		r, sv := out[member], st.Members[member]
		// holt refuses a member named as a service, its own most likely: api's api.
		id := member
		if taken[id] || strings.HasPrefix(id, "gw-") || strings.HasPrefix(id, "proxy-") || strings.HasPrefix(id, "holt-") {
			id += "-img"
		}
		if id != member {
			if _, dup := st.Members[id]; dup || taken[id] {
				return "", "", fmt.Errorf("%s: no name is free for it beside the stack's services", sv.Image)
			}
			st.Members[id] = sv
			delete(st.Members, member)
		}
		mdir := filepath.Join(root, id)
		for file, data := range r.files {
			path := filepath.Join(mdir, file)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return "", "", err
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				return "", "", err
			}
		}
		if _, err := os.Stat(filepath.Join(mdir, ".git")); errors.Is(err, fs.ErrNotExist) {
			if out, err := exec.Command("git", "-C", mdir, "init", "--quiet").CombinedOutput(); err != nil {
				return "", "", fmt.Errorf("git init %s: %w: %s", mdir, err, strings.TrimSpace(string(out)))
			}
		}
		members[id] = map[string]string{"path": mdir}
		if dir == "" {
			dir = mdir
		}
		for svc, hosts := range sv.Recipe.Egress {
			switch {
			case !slices.Contains(r.services, svc):
				return "", "", fmt.Errorf("%s: its recipe sets the egress of %s, which is no service of its own", sv.Image, svc)
			case slices.Contains(hosts, "*"):
				egress[svc] = "open"
			case len(hosts) > 0:
				egress[svc] = map[string]any{"allow": hosts}
			}
		}
	}
	if dir == "" {
		return "", "", fmt.Errorf("%s has no servers", image)
	}
	ws, err := yaml.Marshal(map[string]any{"name": name, "members": members,
		"network": map[string]any{"default": map[string]string{"egress": "deny"}, "egress": egress}})
	if err != nil {
		return "", "", err
	}
	rec, _ := json.MarshalIndent(st, "", "  ")
	for file, data := range map[string][]byte{filepath.Join(root, "stack.json"): rec, root + ".yml": append([]byte("# Written by holt run; holt run "+image+" writes it again.\n"), ws...)} {
		if err := os.WriteFile(file, data, 0o644); err != nil {
			return "", "", err
		}
	}
	return name, dir, nil
}

// SetPath has a member of a stack run from a checkout of its repo, for holt
// edit: the workspace file names that path until holt run writes it again.
func SetPath(name, member, path string) error {
	file := filepath.Join(Root(), name+".yml")
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	members, _ := doc["members"].(map[string]any)
	if _, ok := members[member]; !ok {
		return fmt.Errorf("%s has no member %q", name, member)
	}
	members[member] = map[string]string{"path": path}
	if data, err = yaml.Marshal(doc); err != nil {
		return err
	}
	return os.WriteFile(file, data, 0o644)
}

// holtKeys are the holt.yml keys a recipe keeps: none runs a command on the
// host or reads a file there. Hooks, processes, link_files, seed and a
// preset are the author's own machine's.
// shortcut: secrets are dropped, since a backend may be a file or a plugin
// on the host; keep them once holt run asks a person to approve a recipe.
var holtKeys = []string{"project", "services", "env", "compose_files", "compose_profiles", "web_port", "web_subdomains", "routes", "provides", "needs"}

// serviceKeys are the compose service keys a recipe may use: none reaches
// the host beyond the ports holt publishes on loopback.
// shortcut: an allow-list, so a bind mount or a capability is refused
// outright; when a recipe needs one, list it for a person to approve.
var serviceKeys = []string{"image", "build", "command", "entrypoint", "environment", "ports", "expose", "depends_on",
	"healthcheck", "volumes", "working_dir", "user", "init", "restart", "stop_grace_period", "stop_signal", "labels",
	"profiles", "platform", "tty", "stdin_open", "pull_policy"}

// A named volume or an anonymous one, never a path of the host.
var volumeRE = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_.-]*:)?/[^:]*(:(ro|rw))?$`)

func composeFiles(holtYML []byte) ([]string, error) {
	var hf struct {
		ComposeFiles []string       `yaml:"compose_files"`
		Components   map[string]any `yaml:"components"`
	}
	if err := yaml.Unmarshal(holtYML, &hf); err != nil {
		return nil, fmt.Errorf("holt.yml: %w", err)
	}
	if len(hf.Components) > 0 {
		return nil, errors.New("holt.yml has components: a recipe is a repo of one")
	}
	if len(hf.ComposeFiles) == 0 {
		return nil, errors.New("holt.yml lists no compose_files: a recipe is a server that runs in a container")
	}
	for _, f := range hf.ComposeFiles {
		ext := filepath.Ext(f)
		hidden := slices.ContainsFunc(strings.Split(filepath.ToSlash(f), "/"), func(p string) bool { return strings.HasPrefix(p, ".") })
		// holt.local.yml would be read back as config, hooks and all.
		if !filepath.IsLocal(f) || hidden || ext != ".yml" && ext != ".yaml" || strings.HasPrefix(filepath.Base(f), "holt.") {
			return nil, fmt.Errorf("compose_files %q: a recipe's are .yml files inside the repo, in no hidden folder and not named holt.*", f)
		}
	}
	return hf.ComposeFiles, nil
}

// render is the recipe's files as holt run writes them: holt.yml cut down
// to holtKeys with the preset off and workspace as its workspace, and each
// compose file checked, its services that build bound to image. builders
// names those, services every service.
func (r Recipe) render(image, workspace string) (out map[string][]byte, builders, services []string, err error) {
	files, err := composeFiles([]byte(r.Files["holt.yml"]))
	if err != nil {
		return nil, nil, nil, err
	}
	var hf map[string]any
	if err := yaml.Unmarshal([]byte(r.Files["holt.yml"]), &hf); err != nil {
		return nil, nil, nil, fmt.Errorf("holt.yml: %w", err)
	}
	safe := map[string]any{"preset": "none", "workspace": workspace}
	for _, k := range holtKeys {
		if v, ok := hf[k]; ok {
			safe[k] = v
		}
	}
	if svcs, _ := safe["services"].(map[string]any); svcs != nil {
		for _, v := range svcs {
			if opts, ok := v.(map[string]any); ok {
				delete(opts, "driver") // native is a process on the host
			}
		}
	}
	out = map[string][]byte{}
	if out["holt.yml"], err = yaml.Marshal(safe); err != nil {
		return nil, nil, nil, err
	}
	for _, f := range files {
		src, ok := r.Files[f]
		if !ok {
			return nil, nil, nil, fmt.Errorf("the recipe lacks its compose file %s", f)
		}
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		b, err := bind(doc, image)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		builders = append(builders, b...)
		svcs, _ := doc["services"].(map[string]any)
		services = append(services, slices.Sorted(maps.Keys(svcs))...)
		if out[f], err = yaml.Marshal(doc); err != nil {
			return nil, nil, nil, err
		}
	}
	return out, builders, services, nil
}

// bind checks one compose file against what a recipe may ask of the
// machine it runs on, and points each service that builds at image.
func bind(doc map[string]any, image string) (builders []string, err error) {
	svcs, _ := doc["services"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(svcs)) {
		// Before the variables are looked for: build reads holt's own, such
		// as HOLT_CHECKOUT_WEB, and a recipe never builds.
		if svc, ok := svcs[name].(map[string]any); ok && svc["build"] != nil {
			delete(svc, "build")
			svc["image"], svc["pull_policy"] = image, "missing" // holt run has it by now
			builders = append(builders, name)
		}
	}
	if s := variable(doc); s != "" {
		// docker compose would fill it from the env of whoever runs the recipe.
		return nil, fmt.Errorf("%q reads a variable: a recipe's compose files read none of the machine they run on; write the value, or $$ for a literal $", s)
	}
	for k, v := range doc {
		switch {
		case k == "services" || k == "name" || strings.HasPrefix(k, "x-"):
		case k == "volumes":
			vols, _ := v.(map[string]any)
			for name, def := range vols {
				if m, ok := def.(map[string]any); def != nil && (!ok || len(m) > 0) {
					return nil, fmt.Errorf("volume %s: a recipe's volumes take no options", name)
				}
			}
		default:
			return nil, fmt.Errorf("top-level %s: a recipe's compose files have services and volumes only", k)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(svcs)) {
		svc, ok := svcs[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("service %s is not a mapping", name)
		}
		for k := range svc {
			if !slices.Contains(serviceKeys, k) {
				return nil, fmt.Errorf("service %s: %s: a recipe's services use only %s", name, k, strings.Join(serviceKeys, ", "))
			}
		}
		vols, ok := svc["volumes"].([]any)
		if svc["volumes"] != nil && !ok {
			return nil, fmt.Errorf("service %s: volumes is not a list", name)
		}
		for _, v := range vols {
			if s, ok := v.(string); !ok || !volumeRE.MatchString(s) {
				return nil, fmt.Errorf("service %s: volume %v: a recipe mounts named volumes only, as data:/var/lib/data; keep a mount of the checkout in a compose file holt.yml does not list", name, v)
			}
		}
	}
	return builders, nil
}

// variable is the first string under v that compose would interpolate, ""
// for none.
func variable(v any) string {
	switch t := v.(type) {
	case string:
		if strings.Contains(strings.ReplaceAll(t, "$$", ""), "$") {
			return t
		}
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(t)) {
			if s := variable(t[k]); s != "" {
				return s
			}
		}
	case []any:
		for _, x := range t {
			if s := variable(x); s != "" {
				return s
			}
		}
	}
	return ""
}
