package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// buildPaths is every file and folder a compose file makes docker read code
// from, beyond its own folder: build contexts, dockerfiles, additional
// contexts, the host side of bind mounts, and the compose files it includes
// or extends, followed through those. dynamic reports a path compose would
// interpolate (${...}), which holt cannot pin to one place: the value, or one
// overriding a default, can come from a .env the source ships. Remote contexts
// (a git or http URL) are returned as they are written.
func buildPaths(file string) (paths []string, dynamic bool, err error) {
	seen := map[string]bool{}
	queue := []string{file}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		if seen[f] {
			continue
		}
		seen[f] = true
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, false, fmt.Errorf("compose_files %s: %w", f, err)
		}
		var doc struct {
			Include  []yaml.Node `yaml:"include"`
			Services map[string]struct {
				Build   yaml.Node   `yaml:"build"`
				Extends yaml.Node   `yaml:"extends"` // a service of this file, or {service, file}
				Volumes []yaml.Node `yaml:"volumes"` // src:dst[:mode], or {type, source, target}
			} `yaml:"services"`
			Volumes map[string]struct {
				DriverOpts map[string]string `yaml:"driver_opts"` // {type: none, o: bind, device: path} is a bind mount
			} `yaml:"volumes"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, false, fmt.Errorf("compose_files %s: %w", f, err)
		}
		dir := filepath.Dir(f)
		var refs, files []string
		for _, v := range doc.Volumes {
			if o := v.DriverOpts; strings.Contains(o["o"], "bind") && o["device"] != "" {
				refs = append(refs, o["device"])
			}
		}
		for _, n := range doc.Include {
			if n.Kind == yaml.ScalarNode {
				files = append(files, n.Value)
				continue
			}
			var inc struct {
				Path yaml.Node `yaml:"path"`
			}
			n.Decode(&inc)
			if inc.Path.Kind == yaml.ScalarNode {
				files = append(files, inc.Path.Value)
			}
			for _, p := range inc.Path.Content {
				files = append(files, p.Value)
			}
		}
		for _, svc := range doc.Services {
			if svc.Extends.Kind == yaml.MappingNode {
				var e struct {
					File string `yaml:"file"`
				}
				if err := svc.Extends.Decode(&e); err != nil {
					return nil, false, fmt.Errorf("compose_files %s: %w", f, err)
				}
				if e.File != "" {
					files = append(files, e.File)
				}
			}
			// Bind mounts: code the service runs can live there too. Named volumes are not paths.
			for _, v := range svc.Volumes {
				if v.Kind == yaml.AliasNode {
					v = *v.Alias
				}
				switch v.Kind {
				case yaml.ScalarNode:
					src, _, ok := strings.Cut(v.Value, ":")
					if ok && (strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") || strings.HasPrefix(src, "~") || strings.Contains(src, "$")) {
						refs = append(refs, src)
					}
				case yaml.MappingNode:
					var m struct {
						Type   string `yaml:"type"`
						Source string `yaml:"source"`
					}
					if err := v.Decode(&m); err != nil {
						return nil, false, fmt.Errorf("compose_files %s: %w", f, err)
					}
					if m.Type == "bind" && m.Source != "" {
						refs = append(refs, m.Source)
					}
				}
			}
			switch svc.Build.Kind {
			case yaml.ScalarNode:
				refs = append(refs, svc.Build.Value)
			case yaml.MappingNode:
				var b struct {
					Context    string    `yaml:"context"`
					Dockerfile string    `yaml:"dockerfile"`
					Additional yaml.Node `yaml:"additional_contexts"` // {name: path} or [name=path]
				}
				if err := svc.Build.Decode(&b); err != nil {
					return nil, false, fmt.Errorf("compose_files %s: %w", f, err)
				}
				ctx := b.Context
				if ctx == "" {
					ctx = "."
				}
				refs = append(refs, ctx)
				switch {
				case filepath.IsAbs(b.Dockerfile): // read where it is, whatever the context
					refs = append(refs, b.Dockerfile)
				case b.Dockerfile != "" && !remote(ctx):
					refs = append(refs, filepath.Join(ctx, b.Dockerfile))
				}
				var additional []string
				switch b.Additional.Kind {
				case yaml.MappingNode:
					for i := 1; i < len(b.Additional.Content); i += 2 {
						additional = append(additional, b.Additional.Content[i].Value)
					}
				case yaml.SequenceNode:
					for _, n := range b.Additional.Content {
						if _, path, ok := strings.Cut(n.Value, "="); ok {
							additional = append(additional, path)
						}
					}
				}
				for _, a := range additional {
					if !strings.Contains(a, ":") || remote(a) { // name:tag and docker-image:// are images, not code here
						refs = append(refs, a)
					}
				}
			}
		}
		for _, r := range append(refs, files...) {
			switch {
			case strings.Contains(r, "$"):
				dynamic = true
			case remote(r):
				paths = append(paths, r)
			default:
				paths = append(paths, expand(r, dir))
			}
		}
		for _, r := range files {
			if !strings.Contains(r, "$") && !remote(r) {
				queue = append(queue, expand(r, dir))
			}
		}
	}
	return paths, dynamic, nil
}

func remote(ref string) bool {
	return strings.Contains(ref, "://") || strings.HasPrefix(ref, "git@") || strings.HasPrefix(ref, "github.com/")
}
