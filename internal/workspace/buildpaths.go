package workspace

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// buildPaths is every file and folder a compose file makes docker read code
// from, beyond its own folder: build contexts, dockerfiles, additional
// contexts, the host side of bind mounts, config and secret files, services'
// env and label files, the compose files it includes or extends, followed
// through those, and the env files an include interpolates its files with. dynamic reports a path compose would
// interpolate (${...}), which holt cannot pin to one place: the value, or one
// overriding a default, can come from a .env the source ships. holt's own
// variables are the exception, as holt sets them in compose's environment,
// which a .env never overrides: HOLT_WORKSPACE_DIR is wsDir, and a path under
// a member's HOLT_CHECKOUT_<MEMBER>, a key of members, is that member's code,
// not the source's: it is returned at the member's path, its files not read.
// Remote contexts (a git or http URL) are returned as they are written.
//
// Relative paths resolve against base, as compose resolves them: the first
// file's folder for every file of a -f set, an include's project_directory
// (else its first file's folder) for what it includes, and its own folder for
// a file extends names. A file in a list after a member's resolves its
// relative paths from the member's folder, which is wherever holt up runs the
// member, known only then: a path inside it is the member's code, named by
// its path at the member's path, and one out of it is dynamic.
//
// A file holt cannot read or parse makes dynamic, not an error: one missing on
// this machine must not fail every workspace's Load, and compose would refuse
// it anyway.
func buildPaths(file, base, wsDir string, members map[string]string) (paths []string, dynamic bool) {
	type item struct {
		file, base string
		member     bool // base is a member's folder
	}
	seen := map[item]bool{}
	queue := []item{{file, base, false}}
files:
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		if seen[it] {
			continue
		}
		seen[it] = true
		f, dir := it.file, it.base
		// local is a relative path of a file whose base is a member's folder.
		local := func(p string) bool {
			return it.member && p != "~" && !strings.HasPrefix(p, "~/") && !filepath.IsAbs(p)
		}
		data, err := os.ReadFile(f)
		if err != nil {
			dynamic = true
			continue
		}
		var doc struct {
			Include  []yaml.Node `yaml:"include"`
			Services map[string]struct {
				Build   yaml.Node   `yaml:"build"`
				Extends yaml.Node   `yaml:"extends"` // a service of this file, or {service, file}
				Volumes []yaml.Node `yaml:"volumes"` // src:dst[:mode], or {type, source, target}
				// The container's environment and labels: path, [path], or [{path}].
				EnvFile   yaml.Node `yaml:"env_file"`
				LabelFile yaml.Node `yaml:"label_file"`
			} `yaml:"services"`
			Volumes map[string]struct {
				DriverOpts map[string]string `yaml:"driver_opts"` // {type: none, o: bind, device: path} is a bind mount
			} `yaml:"volumes"`
			// Host files mounted into services, as a bind mount is.
			Configs map[string]struct {
				File string `yaml:"file"`
			} `yaml:"configs"`
			Secrets map[string]struct {
				File string `yaml:"file"`
			} `yaml:"secrets"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			dynamic = true
			continue files
		}
		var refs, files []string
		var next []item // files read next, each with the base its paths resolve against
		// follow returns the folder an include's .env is read from: none for a member's own.
		follow := func(set []string, base string) string {
			env, fromMember := base, false
			for i, p := range set {
				p, member := holtVars(p, wsDir, members)
				if member {
					if i == 0 && base == "" {
						base = filepath.Dir(p) // compose resolves the rest of the list from the member's folder
						fromMember = true
					} else if base != filepath.Dir(p) {
						dynamic = true // its relative paths resolve into the source, from a file holt does not read
					}
					continue
				}
				if strings.Contains(p, "$") || remote(p) {
					continue
				}
				if local(p) {
					dynamic = true // its paths resolve from a folder known only at run time
					continue
				}
				p = expand(p, dir)
				if i == 0 && base == "" {
					base = filepath.Dir(p)
					env = base
				}
				next = append(next, item{p, base, fromMember})
			}
			return env
		}
		// An include's files are interpolated from its env_file, else its project_directory's .env.
		envFiles := func(n yaml.Node, base string) {
			switch n := deref(&n); {
			case n.Kind == yaml.ScalarNode:
				refs = append(refs, n.Value)
			case n.Kind == yaml.SequenceNode:
				for _, e := range n.Content {
					refs = append(refs, deref(e).Value)
				}
			case base != "":
				refs = append(refs, filepath.Join(base, ".env"))
			}
		}
		for _, c := range doc.Configs {
			if c.File != "" {
				refs = append(refs, c.File)
			}
		}
		for _, c := range doc.Secrets {
			if c.File != "" {
				refs = append(refs, c.File)
			}
		}
		for _, v := range doc.Volumes {
			if o := v.DriverOpts; strings.Contains(o["o"], "bind") && o["device"] != "" {
				refs = append(refs, o["device"])
			}
		}
		for _, n := range doc.Include {
			n := deref(&n)
			if n.Kind == yaml.ScalarNode {
				files = append(files, n.Value)
				envFiles(yaml.Node{}, follow([]string{n.Value}, ""))
				continue
			}
			var inc struct {
				Path       yaml.Node `yaml:"path"`
				ProjectDir string    `yaml:"project_directory"`
				EnvFile    yaml.Node `yaml:"env_file"`
			}
			n.Decode(&inc)
			var set []string
			if path := deref(&inc.Path); path.Kind == yaml.ScalarNode {
				set = append(set, path.Value)
			} else {
				for _, p := range path.Content {
					set = append(set, deref(p).Value)
				}
			}
			files = append(files, set...)
			incBase := ""
			if strings.Contains(inc.ProjectDir, "$") || inc.ProjectDir != "" && local(inc.ProjectDir) {
				dynamic = true
			} else if inc.ProjectDir != "" {
				incBase = expand(inc.ProjectDir, dir)
			}
			envFiles(inc.EnvFile, follow(set, incBase))
		}
		for _, svc := range doc.Services {
			for _, n := range []*yaml.Node{deref(&svc.EnvFile), deref(&svc.LabelFile)} {
				items := []*yaml.Node{n}
				if n.Kind == yaml.SequenceNode {
					items = n.Content
				}
				for _, e := range items {
					if e = deref(e); e.Kind == yaml.MappingNode {
						var f struct {
							Path string `yaml:"path"`
						}
						if err := e.Decode(&f); err != nil {
							dynamic = true
							continue files
						}
						if f.Path != "" {
							refs = append(refs, f.Path)
						}
					} else if e.Kind == yaml.ScalarNode && e.Value != "" {
						refs = append(refs, e.Value)
					}
				}
			}
			if extends := deref(&svc.Extends); extends.Kind == yaml.MappingNode {
				var e struct {
					File string `yaml:"file"`
				}
				if err := extends.Decode(&e); err != nil {
					dynamic = true
					continue files
				}
				if e.File != "" {
					files = append(files, e.File)
					if p, member := holtVars(e.File, wsDir, members); local(p) {
						dynamic = true
					} else if !member && !strings.Contains(p, "$") && !remote(p) {
						p = expand(p, dir)
						next = append(next, item{p, filepath.Dir(p), false})
					}
				}
			}
			// Bind mounts: code the service runs can live there too. Named volumes are not paths.
			for _, v := range svc.Volumes {
				v := deref(&v)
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
						dynamic = true
						continue files
					}
					if m.Type == "bind" && m.Source != "" {
						refs = append(refs, m.Source)
					}
				}
			}
			switch build := deref(&svc.Build); build.Kind {
			case yaml.ScalarNode:
				refs = append(refs, build.Value)
			case yaml.MappingNode:
				var b struct {
					Context    string    `yaml:"context"`
					Dockerfile string    `yaml:"dockerfile"`
					Additional yaml.Node `yaml:"additional_contexts"` // {name: path} or [name=path]
				}
				if err := build.Decode(&b); err != nil {
					dynamic = true
					continue files
				}
				ctx := b.Context
				if ctx == "" {
					ctx = "."
				}
				refs = append(refs, ctx)
				// As compose does, interpolated before asking whether it is absolute.
				if df, _ := holtVars(b.Dockerfile, wsDir, members); filepath.IsAbs(df) {
					b.Dockerfile = df
				}
				switch {
				case filepath.IsAbs(b.Dockerfile): // read where it is, whatever the context
					refs = append(refs, b.Dockerfile)
				case b.Dockerfile != "" && (strings.Contains(ctx, "$") || strings.Contains(b.Dockerfile, "$") && !remote(ctx)):
					// Not cleaned: a .. would cancel a variable in either and hide it.
					refs = append(refs, ctx+"/"+b.Dockerfile)
				case b.Dockerfile != "" && !remote(ctx):
					refs = append(refs, filepath.Join(ctx, b.Dockerfile))
				}
				var additional []string
				switch add := deref(&b.Additional); add.Kind {
				case yaml.MappingNode:
					for i := 1; i < len(add.Content); i += 2 {
						additional = append(additional, deref(add.Content[i]).Value)
					}
				case yaml.SequenceNode:
					for _, n := range add.Content {
						if _, path, ok := strings.Cut(deref(n).Value, "="); ok {
							additional = append(additional, path)
						}
					}
				}
				for _, a := range additional {
					// name:tag and docker-image:// are images, not code here; ${X:-../lib} is a path, interpolated
					if strings.Contains(a, "$") || !strings.Contains(a, ":") || remote(a) {
						refs = append(refs, a)
					}
				}
			}
		}
		for _, r := range append(refs, files...) {
			r, member := holtVars(r, wsDir, members)
			switch {
			case member: // the member's checkout, named by its path: its own code, not the source's
				paths = append(paths, r)
			case strings.Contains(r, "$"):
				dynamic = true
			case remote(r):
				paths = append(paths, r)
			case local(r):
				if c := filepath.Clean(r); c == ".." || strings.HasPrefix(c, "../") {
					dynamic = true
				} else {
					paths = append(paths, filepath.Join(dir, c))
				}
			default:
				paths = append(paths, expand(r, dir))
			}
		}
		queue = append(queue, next...)
	}
	return paths, dynamic
}

// deref is the node an alias (*name) stands for: a raw yaml.Node keeps the alias.
func deref(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

// holtRef is a path that starts with one of holt's variables, as ${NAME} or $NAME.
var holtRef = regexp.MustCompile(`^\$(?:\{(HOLT_[A-Z0-9_]+)\}|(HOLT_[A-Z0-9_]+))(/.*)?$`)

// holtVars puts wsDir in for a leading HOLT_WORKSPACE_DIR, and a member's
// path for its variable in members, reporting member. Any other form, such as
// a default (${HOLT_CHECKOUT_WEB:-..}), a .. in the path or a
// HOLT_CHECKOUT_ of no member, which a .env can set, is returned as it is.
func holtVars(p, wsDir string, members map[string]string) (_ string, member bool) {
	m := holtRef.FindStringSubmatch(p)
	// A .. stays dynamic: a path that does not exist is not cleaned by expand, so
	// a prefix check would take ${HOLT_WORKSPACE_DIR}/ach/../../x as inside ach.
	if m == nil || strings.Contains(m[3], "$") || slices.Contains(strings.Split(m[3], "/"), "..") {
		return p, false
	}
	switch name := m[1] + m[2]; {
	case name == "HOLT_WORKSPACE_DIR":
		return wsDir + m[3], false
	case members[name] != "":
		return filepath.Clean(members[name] + m[3]), true
	}
	return p, false
}

func remote(ref string) bool {
	return strings.Contains(ref, "://") || strings.HasPrefix(ref, "git@") || strings.HasPrefix(ref, "github.com/")
}
