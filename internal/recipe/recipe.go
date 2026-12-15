// Package recipe carries a server's holt.yml and compose files inside its
// image, as a label: holt push packs what holt up runs for a checkout, and holt run
// unpacks a pulled image's into a folder holt up can run.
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

	"github.com/mbroadhead/holt/internal/registry"
)

// Label is the image label that holds an encoded Recipe.
const Label = "dev.holt.recipe"

// Recipe is a server as its author's repo describes it.
type Recipe struct {
	Files map[string]string `json:"files"` // holt.yml and its compose_files, by path from the repo root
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
	_, builders, err := r.render("-")
	if err != nil {
		return r, "", err
	}
	if len(builders) != 1 {
		return r, "", fmt.Errorf("a recipe's image is built by one compose service with build:, and these files have %d", len(builders))
	}
	return r, builders[0], nil
}

// Dir is the folder an image's recipe is unpacked to, the same for every
// tag: <state>/recipes/<registry>/<path>.
func Dir(image string) (string, error) {
	name, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("%q is not an image name such as ghcr.io/acme/api:1.4", image)
	}
	return filepath.Join(registry.StateDir(), "recipes", name), nil
}

// Unpack writes the recipe to dir, a git repo of its own so holt up takes
// it for a checkout, with the service that built bound to image.
func (r Recipe) Unpack(dir, image string) error {
	out, _, err := r.render(image)
	if err != nil {
		return err
	}
	for name, data := range out {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, data, 0o644); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, fs.ErrNotExist) {
		if out, err := exec.Command("git", "-C", dir, "init", "--quiet").CombinedOutput(); err != nil {
			return fmt.Errorf("git init %s: %w: %s", dir, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// holtKeys are the holt.yml keys a recipe keeps: none runs a command on the
// host or reads a file there. Hooks, processes, link_files, seed and a
// preset are the author's own machine's.
// shortcut: secrets are dropped, since a backend may be a file or a plugin
// on the host; keep them once holt run asks a person to approve a recipe.
var holtKeys = []string{"project", "services", "env", "compose_files", "compose_profiles", "web_port", "provides", "needs"}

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
// to holtKeys with the preset and workspaces off, and each compose file
// checked, its services that build bound to image. builders names them.
func (r Recipe) render(image string) (out map[string][]byte, builders []string, err error) {
	files, err := composeFiles([]byte(r.Files["holt.yml"]))
	if err != nil {
		return nil, nil, err
	}
	var hf map[string]any
	if err := yaml.Unmarshal([]byte(r.Files["holt.yml"]), &hf); err != nil {
		return nil, nil, fmt.Errorf("holt.yml: %w", err)
	}
	safe := map[string]any{"preset": "none", "workspace": "none"}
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
		return nil, nil, err
	}
	for _, f := range files {
		src, ok := r.Files[f]
		if !ok {
			return nil, nil, fmt.Errorf("the recipe lacks its compose file %s", f)
		}
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		b, err := bind(doc, image)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		builders = append(builders, b...)
		if out[f], err = yaml.Marshal(doc); err != nil {
			return nil, nil, err
		}
	}
	return out, builders, nil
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
