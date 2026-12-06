package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

// load is the files as docker compose config resolves them under project:
// relative paths made absolute, variables filled in, ports in long form,
// named volumes and networks named for the project.
func load(ctx context.Context, project string, files, profiles []string) (map[string]any, error) {
	args := []string{"compose", "-p", project}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	for _, p := range profiles {
		args = append(args, "--profile", p)
	}
	cmd := exec.CommandContext(ctx, "docker", append(args, "config", "--format", "json")...)
	cmd.Stderr = os.Stderr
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

func (Driver) Published(ctx context.Context, files, profiles []string) (map[string][]int, error) {
	doc, err := load(ctx, "holt-import", files, profiles)
	if err != nil {
		return nil, err
	}
	return published(doc), nil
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
// a name or marks a network external.
// It returns each service's container port for a network policy: the one it
// publishes, or 0.
func mergeImported(doc, imported map[string]any, inst *registry.Instance, labels map[string]string, policy bool) (map[string]int, error) {
	services := doc["services"].(map[string]any)
	pub := published(imported)
	gated := map[string]int{}
	svcs, _ := imported["services"].(map[string]any)
	for name, raw := range svcs {
		svc, _ := raw.(map[string]any)
		delete(svc, "container_name")
		// load turned on only the profiles wanted, so whatever it kept runs.
		delete(svc, "profiles")
		var ports []string
		for i, t := range pub[name] {
			proto := ""
			if pm, _ := svc["ports"].([]any)[i].(map[string]any); pm["protocol"] == "udp" {
				proto = "/udp"
			}
			ports = append(ports, fmt.Sprintf("127.0.0.1:%d:%d%s", inst.Ports[driver.PortKey(name, i, t)], t, proto))
		}
		delete(svc, "ports")
		if len(ports) > 0 {
			svc["ports"] = ports
		}
		if policy {
			// shortcut: one gateway per container, so one published port under a policy.
			if len(pub[name]) > 1 {
				return nil, fmt.Errorf("compose_files service %s publishes %d ports; under a network policy holt publishes one per container", name, len(pub[name]))
			}
			gated[name] = 0
			if len(pub[name]) == 1 {
				gated[name] = pub[name][0]
			}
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
	return gated, nil
}
