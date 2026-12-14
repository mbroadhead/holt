package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/secrets"
)

// Integration is an outside service an app calls, such as a payments API:
// integrations/<name>.yml beside a source's workspace files, or in the config
// dir. It lists the environments an app may use, with no values. Each
// developer's own credentials are found by holt integrations discover and
// kept in their bindings.yml.
type Integration struct {
	Name string                    `yaml:"name"`
	Envs map[string]IntegrationEnv `yaml:"envs"`
	File string                    `yaml:"-"`
}

// IntegrationEnv is one environment of an integration: a mock answered by intercept,
// or a real host reached by egress with a credential.
type IntegrationEnv struct {
	Class       string                `yaml:"class"` // production: never used by a local instance
	URL         string                `yaml:"url"`   // set as <SERVICE>_URL
	Egress      []string              `yaml:"egress"`
	Intercept   map[string]Intercept  `yaml:"intercept"`
	Credentials map[string]Credential `yaml:"credentials"` // by env var name
}

// Credential is how a developer's own value for one env var is found, or made.
type Credential struct {
	LooksLike string   `yaml:"looks_like"` // a regexp; a value that does not match is refused
	Find      []Lookup `yaml:"find"`       // tried in order by holt integrations discover
	Mint      string   `yaml:"mint"`       // or a value of each instance's own
	Revoke    string   `yaml:"revoke"`
}

// Lookup is one place a credential may already be. Only these run: holt
// never searches beyond what an integration file names.
type Lookup struct {
	OnePassword *struct {
		Tag string `yaml:"tag"`
	} `yaml:"1password"`
	GCP *struct {
		Label   string `yaml:"label"` // key=value
		Project string `yaml:"project"`
	} `yaml:"gcp"`
	Keychain *struct {
		Service string `yaml:"service"`
		Account string `yaml:"account"`
	} `yaml:"keychain"`
	Command string `yaml:"command"` // prints the value, such as a vendor CLI's
}

func (l Lookup) kinds() int {
	n := 0
	for _, set := range []bool{l.OnePassword != nil, l.GCP != nil, l.Keychain != nil, l.Command != ""} {
		if set {
			n++
		}
	}
	return n
}

// IntegrationsDirs are the folders integrations are read from, in Files' order.
func IntegrationsDirs() ([]string, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	dirs := []string{filepath.Join(config.Dir(), "integrations")}
	for _, s := range c.Sources() {
		if usable(s) {
			dirs = append(dirs, filepath.Join(expand(s.Dir(), ""), "integrations"))
		}
	}
	return dirs, nil
}

// Integrations reads every integration, by name; a name already found wins,
// as with workspace files.
func Integrations() (map[string]*Integration, error) {
	dirs, err := IntegrationsDirs()
	if err != nil {
		return nil, err
	}
	out := map[string]*Integration{}
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.yml"))
		sort.Strings(files)
		for _, f := range files {
			if _, seen := out[strings.TrimSuffix(filepath.Base(f), ".yml")]; seen {
				continue
			}
			s, err := loadIntegration(f)
			if err != nil {
				return nil, err
			}
			out[s.Name] = s
		}
	}
	return out, nil
}

func loadIntegration(file string) (*Integration, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var s Integration
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	s.File = file
	if want := strings.TrimSuffix(filepath.Base(file), ".yml"); s.Name != want || !nameRE.MatchString(s.Name) {
		return nil, fmt.Errorf("%s: name must be %q, the file's name", file, want)
	}
	if len(s.Envs) == 0 {
		return nil, fmt.Errorf("%s: no envs", file)
	}
	for en, e := range s.Envs {
		if e.Class != "" && e.Class != "production" {
			return nil, fmt.Errorf("%s: env %s: class %q: the only class is production", file, en, e.Class)
		}
		for _, d := range e.Egress {
			if !domainRE.MatchString(d) {
				return nil, fmt.Errorf("%s: env %s: egress %q is not a domain", file, en, d)
			}
		}
		for name, c := range e.Credentials {
			if !envVarRE.MatchString(name) {
				return nil, fmt.Errorf("%s: env %s: credential %q: the name is an env var name", file, en, name)
			}
			if _, err := regexp.Compile(c.LooksLike); err != nil {
				return nil, fmt.Errorf("%s: env %s: credential %s: looks_like: %w", file, en, name, err)
			}
			if c.Revoke != "" && c.Mint == "" {
				return nil, fmt.Errorf("%s: env %s: credential %s: revoke goes with mint", file, en, name)
			}
			for i, l := range c.Find {
				if l.kinds() != 1 {
					return nil, fmt.Errorf("%s: env %s: credential %s: find %d: name one of 1password, gcp, keychain or command", file, en, name, i+1)
				}
			}
		}
	}
	return &s, nil
}

var envVarRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// URLVar is the env var an integration environment's url is set in.
func URLVar(integration string) string {
	return strings.ToUpper(strings.ReplaceAll(integration, "-", "_")) + "_URL"
}

// applyUses wires each integration environment uses: names into the workspace:
// its url into every member's env, its credentials into secrets (this
// developer's binding, else a minted value), and its egress hosts into each
// member's allow list, or its intercept into the network.
func (ws *Workspace) applyUses() error {
	if len(ws.Uses) == 0 {
		return nil
	}
	reg, err := Integrations()
	if err != nil {
		return err
	}
	b, err := config.LoadBindings()
	if err != nil {
		return err
	}
	for _, sname := range slices.Sorted(maps.Keys(ws.Uses)) {
		ename := ws.Uses[sname]
		s, ok := reg[sname]
		if !ok {
			return fmt.Errorf("uses %s: no integration %q (integrations/<name>.yml beside the workspace files)", sname, sname)
		}
		e, ok := s.Envs[ename]
		if !ok {
			return fmt.Errorf("uses %s: %s: no env %q; it has %s", sname, s.File, ename, strings.Join(slices.Sorted(maps.Keys(s.Envs)), ", "))
		}
		if e.Class == "production" {
			return fmt.Errorf("uses %s: %s: env %s is production, which a local instance never uses", sname, s.File, ename)
		}
		if e.URL != "" {
			for name, m := range ws.Members {
				m.Env = withDefault(m.Env, URLVar(sname), e.URL)
				if m.Compose != nil {
					m.Compose.Env = withDefault(m.Compose.Env, URLVar(sname), e.URL)
				}
				ws.Members[name] = m
			}
		}
		for _, cname := range slices.Sorted(maps.Keys(e.Credentials)) {
			c := e.Credentials[cname]
			if c.LooksLike != "" {
				if ws.LooksLike == nil {
					ws.LooksLike = map[string]string{}
				}
				ws.LooksLike[cname] = c.LooksLike
			}
			if _, own := ws.Secrets.Values[cname]; own {
				continue // the workspace's own secrets: entry wins
			}
			if ws.Secrets.Values == nil {
				ws.Secrets.Values = map[string]secrets.Value{}
			}
			switch from := b.Get(sname, ename, cname); {
			case from != "":
				ws.Secrets.Values[cname] = secrets.Value{From: from, LooksLike: c.LooksLike}
			case c.Mint != "":
				ws.Secrets.Values[cname] = secrets.Value{Mint: c.Mint, Revoke: c.Revoke, LooksLike: c.LooksLike}
			default:
				ws.Unbound = append(ws.Unbound, fmt.Sprintf("%s %s %s", sname, ename, cname))
			}
		}
		if len(e.Egress) > 0 && ws.Network != nil {
			if ws.Network.Egress == nil {
				ws.Network.Egress = map[string]Egress{}
			}
			for name := range ws.Members {
				switch eg := ws.Network.For(name); eg.Mode {
				case "deny":
					ws.Network.Egress[name] = Egress{Mode: "allow", Allow: slices.Clone(e.Egress)}
				case "allow":
					for _, d := range e.Egress {
						if !slices.Contains(eg.Allow, d) {
							eg.Allow = append(eg.Allow, d)
						}
					}
					ws.Network.Egress[name] = eg
				}
			}
		}
		if len(e.Intercept) > 0 {
			if ws.Network == nil {
				ws.Network = &Network{}
				ws.Network.Default.Egress = Egress{Mode: "open"} // what no network section meant
			}
			if ws.Network.Intercept == nil {
				ws.Network.Intercept = map[string]Intercept{}
			}
			for host, i := range e.Intercept {
				if had, ok := ws.Network.Intercept[host]; ok && had != i {
					return fmt.Errorf("uses %s: intercept %s is already sent to %s", sname, host, had.To)
				}
				ws.Network.Intercept[host] = i
			}
		}
	}
	return nil
}

func withDefault(env map[string]string, k, v string) map[string]string {
	if env == nil {
		env = map[string]string{}
	}
	if _, set := env[k]; !set {
		env[k] = v
	}
	return env
}

// ErrUnbound is a credential uses: needs that this developer has not bound.
var ErrUnbound = errors.New("no binding")

// Match is the integration a host belongs to, by an environment's url,
// egress or intercept host ("*.example.com" also matches subdomains); nil
// for none.
func Match(reg map[string]*Integration, host string) *Integration {
	for _, name := range slices.Sorted(maps.Keys(reg)) {
		for _, e := range reg[name].Envs {
			hosts := slices.Collect(maps.Keys(e.Intercept))
			hosts = append(hosts, e.Egress...)
			if u, err := url.Parse(e.URL); err == nil && u.Hostname() != "" {
				hosts = append(hosts, u.Hostname())
			}
			for _, d := range hosts {
				if d == host || strings.HasPrefix(d, "*.") && (host == d[2:] || strings.HasSuffix(host, d[1:])) {
					return reg[name]
				}
			}
		}
	}
	return nil
}
