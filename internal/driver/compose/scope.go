package compose

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/driver"
)

// ScopeName is a component's compose service or volume as an instance runs it.
func ScopeName(component, name string) string { return component + "--" + name }

// componentNet is the network a component's services share, where each
// answers to its own name from the component's compose files.
func componentNet(component string) string { return "c-" + component }

// loadComponents loads each component's compose files and merges them into
// one doc, every service, volume and network renamed for its component.
func loadComponents(ctx context.Context, project string, comps []driver.Component, env map[string]string) (map[string]any, error) {
	merged := map[string]any{"services": map[string]any{}, "volumes": map[string]any{}, "networks": map[string]any{}}
	for _, c := range comps {
		doc, err := load(ctx, project, c.Files, c.Profiles, env)
		if err != nil {
			return nil, fmt.Errorf("component %s: %w", c.Name, err)
		}
		if err := scope(doc, c); err != nil {
			return nil, err
		}
		for _, key := range []string{"services", "volumes", "networks", "configs", "secrets"} {
			m, _ := doc[key].(map[string]any)
			if len(m) == 0 {
				continue
			}
			cur, _ := merged[key].(map[string]any)
			if cur == nil {
				cur = map[string]any{}
				merged[key] = cur
			}
			maps.Copy(cur, m)
		}
	}
	return merged, nil
}

// scope renames one component's doc in place: services, volumes, networks,
// configs and secrets become <component>--<name>, and every reference to
// them follows. Each service joins the component's network under its old
// name, and the default network, where other components reach it by its
// new one. Its wired needs join its environment, ports its outputs need
// published join its ports, and an image binding replaces its build.
func scope(doc map[string]any, c driver.Component) error {
	svcs, _ := doc["services"].(map[string]any)
	rename := func(n string) string { return ScopeName(c.Name, n) }
	renamed := func(key string) map[string]any {
		out := map[string]any{}
		m, _ := doc[key].(map[string]any)
		for n, v := range m {
			if key == "networks" && n == "default" {
				continue
			}
			if v == nil {
				v = map[string]any{}
			}
			if vm, ok := v.(map[string]any); ok {
				delete(vm, "name") // docker compose config fixed it under the project; render names it again
			}
			out[rename(n)] = v
		}
		return out
	}
	vols, nets := renamed("volumes"), renamed("networks")
	nets[componentNet(c.Name)] = map[string]any{}
	doc["volumes"], doc["networks"] = vols, nets
	doc["configs"], doc["secrets"] = renamed("configs"), renamed("secrets")

	var builders []string
	out := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(svcs)) {
		svc, _ := svcs[name].(map[string]any)
		if svc["build"] != nil {
			builders = append(builders, name)
		}
		if deps, ok := svc["depends_on"].(map[string]any); ok {
			nd := map[string]any{}
			for d, v := range deps {
				nd[rename(d)] = v
			}
			svc["depends_on"] = nd
		}
		if links, ok := svc["links"].([]any); ok {
			for i, l := range links {
				s, _ := l.(string)
				target, alias, found := strings.Cut(s, ":")
				if !found {
					alias = target
				}
				links[i] = rename(target) + ":" + alias
			}
		}
		if nm, _ := svc["network_mode"].(string); strings.HasPrefix(nm, "service:") {
			svc["network_mode"] = "service:" + rename(strings.TrimPrefix(nm, "service:"))
		}
		if vf, ok := svc["volumes_from"].([]any); ok {
			for i, v := range vf {
				s, _ := v.(string)
				if !strings.HasPrefix(s, "container:") {
					src, mode, _ := strings.Cut(s, ":")
					vf[i] = strings.TrimSuffix(rename(src)+":"+mode, ":")
				}
			}
		}
		if vs, ok := svc["volumes"].([]any); ok {
			for _, v := range vs {
				if m, _ := v.(map[string]any); m["type"] == "volume" {
					if src, _ := m["source"].(string); src != "" {
						m["source"] = rename(src)
					}
				}
			}
		}
		for _, key := range []string{"configs", "secrets"} {
			if refs, ok := svc[key].([]any); ok {
				for _, r := range refs {
					if m, _ := r.(map[string]any); m != nil {
						if src, _ := m["source"].(string); src != "" {
							m["source"] = rename(src)
						}
					}
				}
			}
		}
		if _, shared := svc["network_mode"]; !shared {
			sn := map[string]any{"default": nil}
			if old, ok := svc["networks"].(map[string]any); ok {
				for n, v := range old {
					if n != "default" {
						sn[rename(n)] = v
					}
				}
			}
			sn[componentNet(c.Name)] = map[string]any{"aliases": []string{name}}
			svc["networks"] = sn
			hosts, _ := svc["extra_hosts"].([]any)
			svc["extra_hosts"] = append(hosts, "host.docker.internal=host-gateway")
		}
		if len(c.Env) > 0 {
			env, _ := svc["environment"].(map[string]any)
			if env == nil {
				env = map[string]any{}
			}
			for k, v := range literal(c.Env) {
				env[k] = v
			}
			svc["environment"] = env
		}
		ports, _ := svc["ports"].([]any)
		have := map[int64]bool{}
		for _, p := range ports {
			if pm, _ := p.(map[string]any); pm != nil {
				if t, ok := pm["target"].(int64); ok {
					have[t] = true
				}
			}
		}
		for _, t := range c.Expose[name] {
			if !have[int64(t)] {
				ports = append(ports, map[string]any{"target": int64(t), "protocol": "tcp"})
			}
		}
		if len(ports) > 0 {
			svc["ports"] = ports
		}
		svc["labels"] = withAny(svc["labels"], "dev.holt.component", c.Name)
		out[rename(name)] = svc
	}
	if c.Image != "" {
		if len(builders) != 1 {
			return fmt.Errorf("component %s: an image binding replaces the one service that builds, and its compose files have %d", c.Name, len(builders))
		}
		svc := out[rename(builders[0])].(map[string]any)
		delete(svc, "build")
		svc["image"] = c.Image
		svc["pull_policy"] = "missing"
	}
	doc["services"] = out
	return nil
}

func withAny(labels any, k, v string) map[string]any {
	out := map[string]any{}
	if m, ok := labels.(map[string]any); ok {
		maps.Copy(out, m)
	}
	out[k] = v
	return out
}
