package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"gopkg.in/yaml.v3"
)

// ComposeServices names the services of compose files and of the files their
// include: brings in, in order, each once; profiles do not matter.
func ComposeServices(files []string) ([]string, error) {
	var names []string
	seen := map[string]bool{}
	var read func(f string) error
	read = func(f string) error {
		if seen[f] {
			return nil
		}
		seen[f] = true
		data, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("compose_files: %w", err)
		}
		var doc struct {
			Services map[string]yaml.Node `yaml:"services"`
			Include  []yaml.Node          `yaml:"include"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("compose_files %s: %w", f, err)
		}
		for n := range doc.Services {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
		// An entry is a path, or a mapping whose path is one path or a list.
		for _, in := range doc.Include {
			var paths []string
			if in.Kind == yaml.ScalarNode {
				paths = []string{in.Value}
			} else {
				var long struct {
					Path yaml.Node `yaml:"path"`
				}
				if err := in.Decode(&long); err != nil {
					return fmt.Errorf("compose_files %s: include: %w", f, err)
				}
				if long.Path.Kind == yaml.ScalarNode {
					paths = []string{long.Path.Value}
				} else if err := long.Path.Decode(&paths); err != nil {
					return fmt.Errorf("compose_files %s: include: %w", f, err)
				}
			}
			for _, p := range paths {
				if !filepath.IsAbs(p) {
					p = filepath.Join(filepath.Dir(f), p)
				}
				if err := read(p); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, f := range files {
		if err := read(f); err != nil {
			return nil, err
		}
	}
	slices.Sort(names)
	return names, nil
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
