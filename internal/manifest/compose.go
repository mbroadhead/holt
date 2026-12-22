package manifest

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"gopkg.in/yaml.v3"
)

// ComposeServices names the services of compose files, in order, each once.
// shortcut: reads top-level services only, not include or profiles; read
// docker compose config instead if a repo needs those.
func ComposeServices(files []string) ([]string, error) {
	var names []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("compose_files: %w", err)
		}
		var doc struct {
			Services map[string]yaml.Node `yaml:"services"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("compose_files %s: %w", f, err)
		}
		for n := range doc.Services {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	slices.Sort(names)
	return names, nil
}

// ComposeDefines names the services of compose files and of the files their
// include: brings in, profiles aside. all is false when an include is not
// one holt can read itself (a ${VARIABLE}, a git or oci source, a path compose
// resolves from another folder): there may be more.
func ComposeDefines(files []string) (names []string, all bool) {
	all = true
	seen := map[string]bool{}
	var read func(f string)
	read = func(f string) {
		if seen[f] {
			return
		}
		seen[f] = true
		var doc struct {
			Services map[string]yaml.Node `yaml:"services"`
			Include  []yaml.Node          `yaml:"include"`
		}
		data, err := os.ReadFile(f)
		if err != nil || yaml.Unmarshal(data, &doc) != nil {
			all = false
			return
		}
		names = slices.AppendSeq(names, maps.Keys(doc.Services))
		// An entry is a path, or a mapping whose path is one path or a list.
		for _, in := range doc.Include {
			var long struct {
				Path yaml.Node `yaml:"path"`
			}
			if in.Kind == yaml.ScalarNode {
				long.Path = in
			} else if in.Decode(&long) != nil {
				all = false
				continue
			}
			paths := []string{long.Path.Value}
			if long.Path.Kind != yaml.ScalarNode && long.Path.Decode(&paths) != nil {
				all = false
				continue
			}
			for _, p := range paths {
				if !filepath.IsAbs(p) {
					p = filepath.Join(filepath.Dir(f), p)
				}
				read(p)
			}
		}
	}
	for _, f := range files {
		read(f)
	}
	slices.Sort(names)
	return slices.Compact(names), all
}

// ComposeVolumes names the named volumes the compose files declare, external
// ones left out: those are not holt's to copy.
func ComposeVolumes(files []string) ([]string, error) {
	var names []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("compose_files: %w", err)
		}
		var doc struct {
			Volumes map[string]*struct {
				External any `yaml:"external"`
			} `yaml:"volumes"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("compose_files %s: %w", f, err)
		}
		for n, v := range doc.Volumes {
			// external: true, or the older external: {name: ...}
			if v != nil && v.External != nil && v.External != false {
				continue
			}
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	slices.Sort(names)
	return names, nil
}
