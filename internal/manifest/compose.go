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
