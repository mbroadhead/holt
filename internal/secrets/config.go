// Package secrets resolves the secrets a workspace or project names. Each
// secret comes from a source backend (gcp, 1password, keychain, file, age or
// a holt-secret-<type> plugin) and may be kept in an age store, so later uses
// need neither the network nor the source's login. Config holds references
// only; values exist in memory, in age files, and in the env of the
// processes holt starts.
package secrets

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/mbroadhead/holt/internal/config"
)

type Config struct {
	Recipients []string                 `yaml:"recipients"` // who team age files are encrypted to
	Backends   map[string]BackendConfig `yaml:"backends"`
	Values     map[string]Value         `yaml:"values"` // by env var name
	// Layers are the backends of each config a workspace's merged one came
	// from: "" the workspace file's, else a member's, by its name. A value
	// reads through its own layer's backends (Value.Layer), then the
	// workspace's, so two members' backends of one name stay two. Nil for
	// a config that was never layered: Backends alone.
	Layers map[string]map[string]BackendConfig `yaml:"-"`
	// Here is the member holt runs as, whose layer a backend named with no
	// secret of its own resolves in: holt secret rekey <store>, or set of a
	// name no config defines yet.
	Here string `yaml:"-"`
}

type BackendConfig struct {
	Type    string `yaml:"type"`    // age, gcp, 1password, keychain, file, or a plugin's type
	File    string `yaml:"file"`    // age: a team file, relative to the config; none means personal
	Project string `yaml:"project"` // gcp
	Account string `yaml:"account"` // 1password
	// Recipients are those of the config that declared this team file, set
	// by Absolute: a merged config's recipients belong to its other files.
	Recipients []string `yaml:"-"`
	// Checkout is the checkout whose config declared this team file, set by
	// InCheckout: a grant names the file relative to it.
	Checkout string `yaml:"-"`
	// Member is the workspace member whose checkout that is, set by the
	// plan: two members' files of one relative path are not one grant.
	Member string `yaml:"-"`
}

type Value struct {
	From   string `yaml:"from"`    // backend[:ref]; ref defaults to the value's name
	Keep   string `yaml:"keep"`    // an age backend that keeps a copy; empty: fetch on every use
	MaxAge string `yaml:"max_age"` // after this, check the source for a new version
	Class  string `yaml:"class"`   // production: never kept
	Value  string `yaml:"value"`   // a literal, for holt.local.yml only
	// Mint is a shell command whose output is a value of the instance's own,
	// made on first use and kept in the personal store under the instance;
	// revoke runs on holt destroy with the value in the secret's env var.
	Mint   string `yaml:"mint"`
	Revoke string `yaml:"revoke"`
	// LooksLike is a regexp every value must match, such as ^test_ for a
	// sandbox key: a live key in its place is refused.
	LooksLike string `yaml:"looks_like"`
	// Guard is a uses: credential's looks_like, checked as well as
	// LooksLike: no layer's own pattern replaces it.
	Guard string `yaml:"-"`
	// Layer is the member whose config defined it, "" the workspace file's;
	// see Config.Layers.
	Layer string `yaml:"-"`
}

// Check refuses a value that does not match looks_like, or the guard.
func (v Value) Check(val []byte) error {
	for _, p := range []string{v.LooksLike, v.Guard} {
		if p == "" {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return fmt.Errorf("looks_like: %w", err)
		}
		if !re.Match(val) {
			return fmt.Errorf("the value does not look like %s; refused", p)
		}
	}
	return nil
}

// Builtin backend types; one of these names needs no backends entry.
var builtin = map[string]bool{"age": true, "gcp": true, "1password": true, "keychain": true, "file": true, "command": true}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
var envRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c Config) Empty() bool {
	return len(c.Values) == 0 && len(c.Backends) == 0 && len(c.Recipients) == 0
}

// HasLiterals names values that hold a literal, which only holt.local.yml may.
func (c Config) HasLiterals() []string {
	var names []string
	for n, v := range c.Values {
		if v.Value != "" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// Absolute makes team file paths absolute against dir, so configs from
// different places can merge.
func (c Config) Absolute(dir string) Config {
	if len(c.Backends) == 0 {
		return c
	}
	out := c
	out.Backends = map[string]BackendConfig{}
	for n, b := range c.Backends {
		if b.File != "" && !filepath.IsAbs(b.File) {
			b.File = filepath.Join(dir, b.File)
		}
		if b.File != "" && len(b.Recipients) == 0 {
			b.Recipients = c.Recipients
		}
		out.Backends[n] = b
	}
	return out
}

// InCheckout is Absolute against a checkout's root, the files remembering
// it, so every worktree or variant of the repo grants them the same.
func (c Config) InCheckout(root string) Config {
	out := c.Absolute(root)
	for n, b := range out.Backends {
		if b.File != "" {
			b.Checkout = root
			out.Backends[n] = b
		}
	}
	return out
}

// recipientsOf is who a team file is encrypted to: its own config's
// recipients, else this config's.
func (c Config) recipientsOf(b BackendConfig) []string {
	if len(b.Recipients) > 0 {
		return b.Recipients
	}
	return c.Recipients
}

// Merge layers o over c: its recipients replace c's, its backends and values win by name.
func (c Config) Merge(o Config) Config {
	out := Config{Recipients: c.Recipients, Backends: map[string]BackendConfig{}, Values: map[string]Value{}}
	if len(o.Recipients) > 0 {
		out.Recipients = o.Recipients
	}
	for _, m := range []Config{c, o} {
		for k, v := range m.Layers {
			if out.Layers == nil {
				out.Layers = map[string]map[string]BackendConfig{}
			}
			out.Layers[k] = v
		}
	}
	for _, m := range []Config{c, o} {
		for k, v := range m.Backends {
			out.Backends[k] = v
		}
		for k, v := range m.Values {
			out.Values[k] = v
		}
	}
	return out
}

// Check validates names, references and rules, so mistakes fail before anything runs.
func (c Config) Check() error {
	for _, nb := range c.allBackends() {
		name, b := nb.name, nb.BackendConfig
		if !nameRE.MatchString(name) {
			return fmt.Errorf("secrets backend %q: use lowercase letters, digits and dashes", name)
		}
		if !nameRE.MatchString(b.Type) {
			return fmt.Errorf("secrets backend %s: type %q is not a backend type or plugin name", name, b.Type)
		}
		if b.File != "" && b.Type != "age" {
			return fmt.Errorf("secrets backend %s: only age backends have a file", name)
		}
		if b.Type == "age" && b.File != "" && len(c.recipientsOf(b)) == 0 {
			return fmt.Errorf("secrets backend %s is a team file, but secrets.recipients is empty", name)
		}
	}
	all := slices.Clone(c.Recipients)
	for _, nb := range c.allBackends() {
		all = append(all, nb.Recipients...)
	}
	for _, r := range all {
		if _, err := ParseRecipient(r); err != nil {
			return fmt.Errorf("secrets recipient %q: %w", short(r), err)
		}
	}
	for name, v := range c.Values {
		if !envRE.MatchString(name) {
			return fmt.Errorf("secret %q: the name is an env var name", name)
		}
		if _, err := regexp.Compile(v.LooksLike); err != nil {
			return fmt.Errorf("secret %s: looks_like: %w", name, err)
		}
		if v.Value != "" {
			continue
		}
		if v.Revoke != "" && v.Mint == "" {
			return fmt.Errorf("secret %s: revoke goes with mint", name)
		}
		if v.Mint != "" {
			if v.From != "" || v.Keep != "" || v.MaxAge != "" {
				return fmt.Errorf("secret %s: a minted secret has no from, keep or max_age; holt keeps it until holt destroy", name)
			}
			continue
		}
		if v.From == "" {
			return fmt.Errorf("secret %s: from is required (or mint)", name)
		}
		if _, _, err := c.backendOf(name, v.From); err != nil {
			return fmt.Errorf("secret %s: %w", name, err)
		}
		if v.Keep != "" {
			if v.Class == "production" {
				return fmt.Errorf("secret %s: a production secret is never kept, so its source's revocation and audit log stay in force; drop keep", name)
			}
			b, _, err := c.backendOf(name, v.Keep)
			if err != nil {
				return fmt.Errorf("secret %s keep: %w", name, err)
			}
			if b.Type != "age" {
				return fmt.Errorf("secret %s: keep must name an age backend, not %s", name, b.Type)
			}
		}
		if v.MaxAge != "" {
			if _, err := config.Duration(v.MaxAge); err != nil {
				return fmt.Errorf("secret %s max_age: %w", name, err)
			}
		}
		if v.Class != "" && v.Class != "production" {
			return fmt.Errorf("secret %s: class %q is unknown; the one class is production", name, v.Class)
		}
	}
	return nil
}

// Describe is what a backend spec names beyond its name, for a grant: its
// type and settings, and for a team file who it is encrypted to, so a change
// to any of them asks holt approve again. Empty for a builtin used as is.
func (c Config) Describe(name, spec string) string {
	bname, _, _ := strings.Cut(spec, ":")
	b, ok, _ := c.lookup(name, bname)
	if !ok {
		return ""
	}
	parts := []string{"type " + b.Type}
	if b.File != "" {
		// Relative to its checkout, so every worktree of a repo grants the same.
		file := b.File
		if rel, err := filepath.Rel(b.Checkout, file); b.Checkout != "" && err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			file = filepath.ToSlash(rel)
		}
		if b.Member != "" {
			file += " of member " + b.Member
		}
		parts = append(parts, "file "+file, "to "+strings.Join(slices.Sorted(slices.Values(c.recipientsOf(b))), " "))
	}
	if b.Project != "" {
		parts = append(parts, "project "+b.Project)
	}
	if b.Account != "" {
		parts = append(parts, "account "+b.Account)
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// backendOf splits backend[:ref] and finds the backend; ref defaults to name.
func (c Config) backendOf(name, spec string) (BackendConfig, string, error) {
	bname, ref, _ := strings.Cut(spec, ":")
	if ref == "" {
		ref = name
	}
	b, ok, err := c.lookup(name, bname)
	if err != nil {
		return BackendConfig{}, "", err
	}
	if ok {
		return b, ref, nil
	}
	if builtin[bname] {
		return BackendConfig{Type: bname}, ref, nil
	}
	return BackendConfig{}, "", fmt.Errorf("no secrets backend %q (secrets.backends names them)", bname)
}

// lookup finds backend bname as secret name sees it: in its own layer,
// or for a name no value defines, Here's; then the workspace file's; then
// the one other layer that has it. Several layers with different backends
// of that name, none of them its own, is an error: holt never picks one.
func (c Config) lookup(name, bname string) (BackendConfig, bool, error) {
	if c.Layers == nil {
		b, ok := c.Backends[bname]
		return b, ok, nil
	}
	own := c.Here
	if v, ok := c.Values[name]; ok {
		own = v.Layer
	}
	for _, l := range []string{own, ""} {
		if b, ok := c.Layers[l][bname]; ok {
			return b, true, nil
		}
	}
	var found []string
	var b BackendConfig
	for _, l := range slices.Sorted(maps.Keys(c.Layers)) {
		if lb, ok := c.Layers[l][bname]; ok {
			if len(found) > 0 && lb.Type == b.Type && lb.File == b.File && lb.Project == b.Project && lb.Account == b.Account {
				continue // the same backend, as two components of one repo have
			}
			found, b = append(found, l), lb
		}
	}
	switch len(found) {
	case 0:
		return BackendConfig{}, false, nil
	case 1:
		return b, true, nil
	}
	return BackendConfig{}, false, fmt.Errorf("secrets backend %s is a different one in members %s; run holt in the checkout of the member you mean, or name it with --member", bname, strings.Join(found, ", "))
}

// namedBackend is one backend with its name.
type namedBackend struct {
	name string
	BackendConfig
}

// allBackends is every backend, each layer's included: for checks that
// look at them all.
func (c Config) allBackends() []namedBackend {
	var out []namedBackend
	for n, b := range c.Backends {
		out = append(out, namedBackend{n, b})
	}
	for _, bs := range c.Layers {
		for n, b := range bs {
			out = append(out, namedBackend{n, b})
		}
	}
	return out
}

func short(s string) string {
	if len(s) > 24 {
		return s[:24] + "…"
	}
	return s
}

// InLayer is c as member's layer of a workspace's config: its values and
// team files name the member, and its backends stay its own layer's, so a
// merge where another member has a backend of the same name keeps both.
func (c Config) InLayer(member string) Config {
	out := c
	out.Values = map[string]Value{}
	for n, v := range c.Values {
		v.Layer = member
		out.Values[n] = v
	}
	out.Backends = map[string]BackendConfig{}
	for n, b := range c.Backends {
		if b.File != "" {
			b.Member = member // two members' files of one relative path are not one grant
		}
		out.Backends[n] = b
	}
	out.Layers = map[string]map[string]BackendConfig{member: out.Backends}
	return out
}

// Backend is the backend a spec of secret name resolves to: one of the
// config's, a builtin's bare type, or zero for none.
func (c Config) Backend(name, spec string) BackendConfig {
	b, _, _ := c.backendOf(name, spec)
	return b
}
