package manifest

import (
	"fmt"
	"os"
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
