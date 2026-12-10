package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"slices"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

// load is the files as docker compose config resolves them under project:
// relative paths made absolute, variables filled in (env over holt's own),
// ports in long form, named volumes and networks named for the project.
func load(ctx context.Context, project string, files, profiles []string, env map[string]string) (map[string]any, error) {
	args := []string{"compose", "-p", project}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	for _, p := range profiles {
		args = append(args, "--profile", p)
	}
	cmd := exec.CommandContext(ctx, "docker", append(args, "config", "--format", "json")...)
	cmd.Stderr = os.Stderr
	if len(env) > 0 {
		cmd.Env = os.Environ()
		for _, k := range slices.Sorted(maps.Keys(env)) {
			cmd.Env = append(cmd.Env, k+"="+env[k])
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("docker compose config of compose_files: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return numbers(doc).(map[string]any), nil
}

// numbers turns JSON numbers back into ints where they are whole, so the
// YAML holt writes says 80, not 80.0 or "80".
func numbers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = numbers(x)
		}
	case []any:
		for i, x := range t {
			t[i] = numbers(x)
		}
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		f, _ := t.Float64()
		return f
	}
	return v
}

func (Driver) Published(ctx context.Context, sets [][]string, profiles []string, env map[string]string) (map[string][]int, error) {
	doc, err := loadSets(ctx, "holt-import", sets, profiles, env)
	if err != nil {
		return nil, err
	}
	return published(doc), nil
}

// loadSets loads each set of files on its own and merges them into one doc.
// A service may appear in one set only: within a set a later file overrides
// an earlier one, as docker compose does; across sets that would be ambiguous.
func loadSets(ctx context.Context, project string, sets [][]string, profiles []string, env map[string]string) (map[string]any, error) {
	merged := map[string]any{}
	from := map[string]string{} // service -> the first file of its set
	for _, files := range sets {
		if len(files) == 0 {
			continue
		}
		doc, err := load(ctx, project, files, profiles, env)
		if err != nil {
			return nil, err
		}
		for key, v := range doc {
			m, ok := v.(map[string]any)
			if !ok {
				if _, seen := merged[key]; !seen {
					merged[key] = v // name and the like: the same for every set
				}
				continue
			}
			cur, _ := merged[key].(map[string]any)
			if cur == nil {
				cur = map[string]any{}
				merged[key] = cur
			}
			for n, item := range m {
				if key == "services" {
					if first, dup := from[n]; dup {
						return nil, fmt.Errorf("compose service %s is in both %s and %s; a service belongs to one member's files or the workspace's", n, first, files[0])
					}
					from[n] = files[0]
				}
				cur[n] = item
			}
		}
	}
	return merged, nil
}

func published(doc map[string]any) map[string][]int {
	out := map[string][]int{}
	svcs, _ := doc["services"].(map[string]any)
	for name, raw := range svcs {
		svc, _ := raw.(map[string]any)
		ports, _ := svc["ports"].([]any)
		for _, p := range ports {
			if pm, ok := p.(map[string]any); ok {
				if t, ok := pm["target"].(int64); ok {
					out[name] = append(out[name], int(t))
				}
			}
		}
		if _, ok := out[name]; !ok {
			out[name] = nil
		}
	}
	return out
}

// mergeImported adds the compose files' services to doc: each published port
// moved to its allocated loopback port, container_name dropped so instances
// never collide, holt's labels added, profiles dropped; their volumes and
// networks come along, each named for the instance even where the file fixes
// a name or marks a network external, and images they build named for the
// instance too.
// It returns, for a network policy, each service's published ports, none for
// a service that publishes nothing.
func mergeImported(doc, imported map[string]any, inst *registry.Instance, labels map[string]string, policy bool) (map[string][]gate, error) {
	services := doc["services"].(map[string]any)
	pub := published(imported)
	gated := map[string][]gate{}
	svcs, _ := imported["services"].(map[string]any)
	// A fixed image: on a service that builds would have every instance, and
	// the repo's own compose project, build over one tag; without it compose
	// names the image <project>-<service>. A service that only runs such an
	// image runs its builder's.
	built := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(svcs)) {
		svc, _ := svcs[name].(map[string]any)
		if img, ok := svc["image"].(string); ok && svc["build"] != nil {
			if _, seen := built[img]; !seen {
				built[img] = Project(inst) + "-" + name
			}
			delete(svc, "image")
		}
	}
	for name, raw := range svcs {
		svc, _ := raw.(map[string]any)
		if img, ok := svc["image"].(string); ok && built[img] != "" {
			svc["image"] = built[img]
		}
		delete(svc, "container_name")
		// Docker makes a missing bind source an empty directory: in a new
		// worktree, a folder git ignores (another repo, keys) is missing.
		vols, _ := svc["volumes"].([]any)
		for _, v := range vols {
			if m, _ := v.(map[string]any); m["type"] == "bind" {
				if src, _ := m["source"].(string); src != "" {
					if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
						fmt.Fprintf(os.Stderr, "holt: warning: compose_files service %s mounts %s, which does not exist; Docker will create it empty (link_files can bring an ignored file from the main checkout)\n", name, src)
					}
				}
			}
		}
		// load turned on only the profiles wanted, so whatever it kept runs.
		delete(svc, "profiles")
		var ports []string
		gated[name] = []gate{}
		for i, t := range pub[name] {
			proto := ""
			if pm, _ := svc["ports"].([]any)[i].(map[string]any); pm["protocol"] == "udp" {
				proto = "/udp"
			}
			host := inst.Ports[driver.PortKey(name, i, t)]
			ports = append(ports, fmt.Sprintf("127.0.0.1:%d:%d%s", host, t, proto))
			gated[name] = append(gated[name], gate{host: host, target: t, udp: proto != ""})
		}
		delete(svc, "ports")
		if len(ports) > 0 {
			svc["ports"] = ports
		}
		l := with(labels, "dev.holt.service", name)
		if old, ok := svc["labels"].(map[string]any); ok {
			for k, v := range old {
				if _, ours := l[k]; !ours {
					l[k] = fmt.Sprint(v)
				}
			}
		}
		svc["labels"] = l
		services[name] = svc
	}
	if vols, ok := imported["volumes"].(map[string]any); ok {
		mine, _ := doc["volumes"].(map[string]any)
		if mine == nil {
			mine = map[string]any{}
		}
		for name, raw := range vols {
			v, _ := raw.(map[string]any)
			if v == nil {
				v = map[string]any{}
			}
			if ext, _ := v["external"].(bool); !ext {
				// A fixed name: in the file would put every instance on one volume.
				v["name"] = Project(inst) + "_" + name
				v["labels"] = with(labels, "dev.holt.service", name)
			}
			mine[name] = v
		}
		doc["volumes"] = mine
	}
	if nets, ok := imported["networks"].(map[string]any); ok && !policy {
		for name, raw := range nets {
			v, _ := raw.(map[string]any)
			if v == nil {
				v = map[string]any{}
				nets[name] = v
			}
			// A fixed name: or external: would put every instance's
			// containers on one network, where service names resolve to
			// another instance's containers.
			delete(v, "external")
			v["name"] = Project(inst) + "_" + name
		}
	}
	for _, key := range []string{"networks", "configs", "secrets"} {
		if m, ok := imported[key].(map[string]any); ok && !(policy && key == "networks") {
			cur, _ := doc[key].(map[string]any)
			if cur == nil {
				cur = map[string]any{}
			}
			maps.Copy(cur, m)
			doc[key] = cur
		}
	}
	if !policy {
		return nil, nil
	}
	return gated, nil
}
