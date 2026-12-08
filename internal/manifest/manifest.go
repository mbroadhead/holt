// Package manifest reads holt.yml and holt.local.yml, rejecting unknown keys.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/secrets"
)

type Manifest struct {
	Project   string                 `yaml:"project"`
	Preset    string                 `yaml:"preset"` // "none" turns detection off
	Services  map[string]ServiceOpts `yaml:"services"`
	Hooks     map[string][]string    `yaml:"hooks"`      // replaces the preset's list per hook
	Processes map[string]Process     `yaml:"processes"`  // replaces the preset's per process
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
}

// Seed is how a new instance's databases start: prepare (empty, left to
// hooks such as db:prepare) or clone (copied from another instance first).
type Seed struct {
	Strategy string `yaml:"strategy"`
	From     string `yaml:"from"` // instance to clone; default the main checkout's
}

// Process is a command holt run starts, such as web.
type Process struct {
	Cmd string `yaml:"cmd"`
}

type ServiceOpts struct {
	Version string `yaml:"version"`
	// Isolation is dedicated (a server per instance, the default) or shared
	// (one server per workspace or project, a database per instance).
	Isolation string `yaml:"isolation"`
	// Driver is compose (the default) or native: a host process from mise.
	Driver string `yaml:"driver"`
}

// Load reads holt.yml then holt.local.yml from root; the local file wins per key.
// Neither file is required.
func Load(root string) (Manifest, error) {
	m := Manifest{Services: map[string]ServiceOpts{}, Hooks: map[string][]string{}}
	for _, name := range []string{"holt.yml", "holt.local.yml"} {
		var part Manifest
		ok, err := read(filepath.Join(root, name), &part)
		if err != nil {
			return m, err
		}
		if !ok {
			continue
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
		m.LinkFiles = append(m.LinkFiles, part.LinkFiles...)
		m.ComposeProfiles = append(m.ComposeProfiles, part.ComposeProfiles...)
		if part.WebPort != "" {
			m.WebPort = part.WebPort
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
		if part.Seed.Strategy != "" {
			m.Seed.Strategy = part.Seed.Strategy
		}
		if part.Seed.From != "" {
			m.Seed.From = part.Seed.From
		}
		if lit := part.Secrets.HasLiterals(); len(lit) > 0 && name == "holt.yml" {
			return m, fmt.Errorf("%s: secret %s holds a literal value; put it in holt.local.yml, which git ignores", filepath.Join(root, name), lit[0])
		}
		m.Secrets = m.Secrets.Merge(part.Secrets.Absolute(root))
	}
	return m, nil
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
