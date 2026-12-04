// Package catalog loads service definitions and renders their templates.
package catalog

import (
	"bytes"
	"fmt"
	"slices"
	"sort"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"

	builtin "github.com/mbroadhead/holt/catalog"
)

// Service is one catalog entry. Every templated string sees Vars.
type Service struct {
	Name           string   `yaml:"name"`
	Versions       []string `yaml:"versions"`
	DefaultVersion string   `yaml:"default_version"`
	Compose        struct {
		Image         string            `yaml:"image"`
		ContainerPort int               `yaml:"container_port"`
		Env           map[string]string `yaml:"env"`
		Volume        string            `yaml:"volume"`
	} `yaml:"compose"`
	Health string `yaml:"health"`
	Shell  string `yaml:"shell"` // what holt sh runs in the container; default sh
	// ShellCheck runs first, under sh -c in the container; if it fails,
	// holt sh runs ShellFallback instead, such as before the app's database exists.
	ShellCheck    string            `yaml:"shell_check"`
	ShellFallback string            `yaml:"shell_fallback"`
	Native        Native            `yaml:"native"`
	Env           map[string]string `yaml:"env"`
}

// Native is how the native driver runs a service: as a host process from a
// mise-installed tool, its data in .Data, bound to 127.0.0.1:.Port.
type Native struct {
	Tool  string `yaml:"tool"`  // mise tool, installed at the service's version
	Init  string `yaml:"init"`  // runs once, while .Data is empty
	Run   string `yaml:"run"`   // the server, in the foreground
	Stop  string `yaml:"stop"`  // signal for a quick clean stop: INT, TERM (default) or QUIT
	Shell string `yaml:"shell"` // holt sh's default, when the container's does not fit
}

// Resolved is a service with its version and driver chosen.
type Resolved struct {
	Service
	Version string
	Driver  string // native, or empty for compose
}

// Vars is what catalog templates can use.
type Vars struct {
	Port     int
	Version  string
	Project  string
	Instance string
	Database string // what the instance's database names start with
	Data     string // native: the service's data directory
	Host     string
	Services map[string]Endpoint // by service name
	Members  map[string]Endpoint // by member name, in a workspace
}

// Endpoint is how to reach a service or member: Port and URL from the host,
// Host through the router, Internal from inside the instance's containers.
type Endpoint struct {
	Port     int
	Host     string
	URL      string
	Internal string
}

// Get returns the built-in definition of name.
// shortcut: built-ins only; ~/.config/holt/services overrides come with the Breadth milestone.
func Get(name string) (Service, error) {
	data, err := builtin.FS.ReadFile("services/" + name + ".yml")
	if err != nil {
		return Service{}, fmt.Errorf("no service %q in the catalog (have: %s)", name, strings.Join(Names(), ", "))
	}
	var s Service
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return Service{}, fmt.Errorf("catalog %s: %w", name, err)
	}
	return s, nil
}

// Names lists the built-in services.
func Names() []string {
	entries, _ := builtin.FS.ReadDir("services")
	var names []string
	for _, e := range entries {
		names = append(names, strings.TrimSuffix(e.Name(), ".yml"))
	}
	return names
}

// Resolve picks each requested service's version, sorted by name.
func Resolve(requested map[string]string) ([]Resolved, error) {
	var out []Resolved
	for name, version := range requested {
		s, err := Get(name)
		if err != nil {
			return nil, err
		}
		if version == "" {
			version = s.DefaultVersion
		}
		if !slices.Contains(s.Versions, version) {
			return nil, fmt.Errorf("%s version %q is not in the catalog (have: %s)", name, version, strings.Join(s.Versions, ", "))
		}
		out = append(out, Resolved{Service: s, Version: version})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Render fills one template string.
func Render(text string, v Vars) (string, error) {
	t, err := template.New("").Option("missingkey=error").Parse(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, v); err != nil {
		return "", err
	}
	return b.String(), nil
}
