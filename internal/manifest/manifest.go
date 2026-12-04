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
)

type Manifest struct {
	Project   string                 `yaml:"project"`
	Preset    string                 `yaml:"preset"` // "none" turns detection off
	Services  map[string]ServiceOpts `yaml:"services"`
	Hooks     map[string][]string    `yaml:"hooks"`      // replaces the preset's list per hook
	LinkFiles []string               `yaml:"link_files"` // added to the preset's
}

type ServiceOpts struct {
	Version string `yaml:"version"`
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
		m.LinkFiles = append(m.LinkFiles, part.LinkFiles...)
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
