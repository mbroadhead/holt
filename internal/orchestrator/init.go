package orchestrator

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/gitwt"
)

// Init writes a starter holt.yml at the checkout's root: the detected preset
// and its services at their default versions, and the other keys as
// comments. It never overwrites one.
func Init(dir string) (string, error) {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return "", err
	}
	path := filepath.Join(id.Root, "holt.yml")
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("%s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	name, err := catalog.Detect(id.Root)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("# What this repo needs to run; holt.local.yml overrides it (holt keeps that file out of git).\n")
	fmt.Fprintf(&b, "# project: %s   # the default, from the repo's directory\n", id.DefaultProject())
	if name == "" {
		fmt.Fprintf(&b, "# preset: none   # none detected (have: %s)\n", strings.Join(catalog.PresetNames(), ", "))
		b.WriteString("# services:\n#   postgres: {}   # have: " + strings.Join(catalog.Names(), ", ") + "\n")
	} else {
		p, err := catalog.GetPreset(name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "preset: %s   # detected; none turns detection off\n", name)
		if len(p.Services) > 0 {
			b.WriteString("services:   # the preset's, at their default versions\n")
			for _, svc := range p.Services {
				s, err := catalog.Get(svc)
				if err != nil {
					return "", err
				}
				fmt.Fprintf(&b, "  %s: { version: %q }\n", svc, s.DefaultVersion)
			}
		}
	}
	files := "docker/compose.yml"
	for _, f := range []string{"compose.yml", "compose.yaml", "docker-compose.yml", "docker-compose.yaml"} {
		if _, err := os.Stat(filepath.Join(id.Root, f)); err == nil {
			files = f
			break
		}
	}
	fmt.Fprintf(&b, `# compose_files: [%s]   # compose files this repo already has, run per instance
# link_files: [.env.local]   # files a worktree links from the main checkout
# hooks:
#   after_create: [bin/setup]
# seed: { strategy: clone }   # new worktrees copy the main checkout's databases
`, files)
	return path, os.WriteFile(path, []byte(b.String()), 0o644)
}
