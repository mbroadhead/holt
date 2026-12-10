package config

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

// Bindings is where this developer's own credential for each integration
// environment lives: integration -> environment -> env var -> a secret's from:,
// such as 1password:op://Dev/abc/credential. References only, never values;
// kept on this machine, never in a repo.
type Bindings map[string]map[string]map[string]string

// BindingsPath is bindings.yml in the config dir.
func BindingsPath() string { return filepath.Join(Dir(), "bindings.yml") }

// LoadBindings reads bindings.yml; a missing file is none.
func LoadBindings() (Bindings, error) {
	b := Bindings{}
	data, err := os.ReadFile(BindingsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&b); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", BindingsPath(), err)
	}
	return b, nil
}

// Get is the binding of one credential, "" for none.
func (b Bindings) Get(service, env, name string) string { return b[service][env][name] }

// Set records one binding.
func (b Bindings) Set(service, env, name, from string) {
	if b[service] == nil {
		b[service] = map[string]map[string]string{}
	}
	if b[service][env] == nil {
		b[service][env] = map[string]string{}
	}
	b[service][env][name] = from
}

// Save writes bindings.yml, readable by this user alone.
func (b Bindings) Save() error {
	data, err := yaml.Marshal(b)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(BindingsPath(), append([]byte("# Written by holt integrations discover: where your own credentials are. No values.\n"), data...), 0o600)
}
