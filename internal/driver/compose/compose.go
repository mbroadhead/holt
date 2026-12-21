// Package compose runs services with docker compose, one project per instance,
// from a compose.yml it renders into the instance's state dir.
package compose

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/egress"
	"github.com/mbroadhead/holt/internal/registry"
)

type Driver struct{}

func (Driver) Name() string { return "compose" }

// Project is the Compose project name for an instance.
func Project(inst *registry.Instance) string {
	if s := registry.Setup(); s != "" {
		return "holt_" + s + "_" + inst.Name // "_" is in no setup or instance name, so no two collide
	}
	return "holt-" + inst.Name
}

func file(inst *registry.Instance) string {
	return filepath.Join(registry.InstanceDir(inst.Name), "compose.yml")
}

// Render builds the compose file. Ports bind to loopback only.
func Render(inst *registry.Instance, spec driver.Spec) ([]byte, error) {
	return render(inst, spec, nil)
}

// render is Render with the compose files' services, as load read them.
func render(inst *registry.Instance, spec driver.Spec, imported map[string]any) ([]byte, error) {
	doc, err := buildDoc(inst, spec, imported)
	if err != nil {
		return nil, err
	}
	if err := applySecrets(doc, spec.Secrets, nil, ""); err != nil {
		return nil, err
	}
	return yaml.Marshal(doc)
}

// buildDoc is the compose doc before holt's secrets join it.
func buildDoc(inst *registry.Instance, spec driver.Spec, imported map[string]any) (map[string]any, error) {
	svcs, apps := spec.Services, spec.Apps
	labels := map[string]string{
		"dev.holt.project":  inst.Project,
		"dev.holt.instance": inst.Name,
		// Which registry owns it, so prune never touches another state dir's.
		"dev.holt.state": registry.StateDir(),
	}
	services := map[string]any{}
	volumes := map[string]any{}
	for _, s := range svcs {
		inner := catalog.Vars{Port: s.Compose.ContainerPort, Version: s.Version, Project: inst.Project, Instance: inst.Name}
		image, err := catalog.Render(s.Compose.Image, inner)
		if err != nil {
			return nil, err
		}
		svcLabels := map[string]string{"dev.holt.service": s.Name}
		for k, v := range labels {
			svcLabels[k] = v
		}
		ports := []string{fmt.Sprintf("127.0.0.1:%d:%d", inst.Ports[s.Name], s.Compose.ContainerPort)}
		for _, n := range slices.Sorted(maps.Keys(s.Compose.ExtraPorts)) {
			ports = append(ports, fmt.Sprintf("127.0.0.1:%d:%d", inst.Ports[catalog.ExtraKey(s.Name, n)], s.Compose.ExtraPorts[n]))
		}
		svc := map[string]any{
			"image":  image,
			"ports":  ports,
			"labels": svcLabels,
		}
		if len(s.Compose.Env) > 0 {
			svc["environment"] = literal(s.Compose.Env)
		}
		if s.Compose.Volume != "" {
			svc["volumes"] = []string{s.Name + ":" + s.Compose.Volume}
			volumes[s.Name] = map[string]any{"labels": svcLabels}
		}
		if s.Health != "" {
			// The health command runs inside the container, so it sees the container port.
			check, err := catalog.Render(s.Health, inner)
			if err != nil {
				return nil, err
			}
			svc["healthcheck"] = map[string]any{
				"test": []string{"CMD-SHELL", check}, "interval": "1s", "timeout": "3s", "retries": 60,
			}
		}
		services[s.Name] = svc
	}
	for _, a := range apps {
		build := map[string]any{"context": a.Context}
		if a.Dockerfile != "" {
			build["dockerfile"] = a.Dockerfile
		}
		appLabels := map[string]string{"dev.holt.service": a.Name}
		for k, v := range labels {
			appLabels[k] = v
		}
		app := map[string]any{
			"build":  build,
			"ports":  []string{fmt.Sprintf("127.0.0.1:%d:%d", inst.Ports[a.Name], a.Port)},
			"labels": appLabels,
			// Host processes of the workspace, from inside the container.
			"extra_hosts": []string{"host.docker.internal:host-gateway"},
		}
		if a.Image != "" {
			delete(app, "build")
			app["image"], app["pull_policy"] = a.Image, "missing"
		}
		if len(a.Env) > 0 {
			app["environment"] = literal(a.Env)
		}
		// Apps start once the services they may need are healthy.
		deps := map[string]any{}
		for _, s := range svcs {
			cond := "service_started"
			if s.Health != "" {
				cond = "service_healthy"
			}
			deps[s.Name] = map[string]string{"condition": cond}
		}
		if len(deps) > 0 {
			app["depends_on"] = deps
		}
		services[a.Name] = app
	}
	doc := map[string]any{"name": Project(inst), "services": services}
	if len(volumes) > 0 {
		doc["volumes"] = volumes
	}
	var gated map[string][]gate
	if imported != nil {
		var err error
		if gated, err = mergeImported(doc, imported, inst, labels, spec.Network != nil); err != nil {
			return nil, err
		}
	}
	if spec.Network != nil {
		ports := gated
		if ports == nil {
			ports = map[string][]gate{}
		}
		for _, s := range svcs {
			gs := []gate{{host: inst.Ports[s.Name], target: s.Compose.ContainerPort}}
			for _, n := range slices.Sorted(maps.Keys(s.Compose.ExtraPorts)) {
				gs = append(gs, gate{host: inst.Ports[catalog.ExtraKey(s.Name, n)], target: s.Compose.ExtraPorts[n]})
			}
			ports[s.Name] = gs
		}
		for _, a := range apps {
			ports[a.Name] = []gate{{host: inst.Ports[a.Name], target: a.Port}}
		}
		// One whose container is in a profile that is off reaches the real host again.
		spec.Network.Intercept = slices.DeleteFunc(slices.Clone(spec.Network.Intercept), func(i driver.Intercept) bool { return services[i.To] == nil })
		if err := applyPolicy(doc, inst, spec.Network, ports, labels); err != nil {
			return nil, err
		}
	}
	return doc, nil
}

func (Driver) Up(ctx context.Context, inst *registry.Instance, spec driver.Spec) error {
	var imported map[string]any
	var restart []string
	var err error
	switch {
	case len(spec.Components) > 0:
		if imported, err = loadComponents(ctx, Project(inst), spec.Components, spec.Env); err != nil {
			return err
		}
	case len(spec.Files) > 0:
		if imported, err = loadSets(ctx, Project(inst), spec.Files, spec.Profiles, spec.Env); err != nil {
			return err
		}
	}
	doc, err := buildDoc(inst, spec, imported)
	if err != nil {
		return err
	}
	if spec.Config != nil {
		*spec.Config, err = yaml.Marshal(doc)
		return err
	}
	if err = os.MkdirAll(registry.InstanceDir(inst.Name), 0o755); err != nil {
		return err
	}
	if svcs, _ := doc["services"].(map[string]any); len(svcs) == 0 {
		// Every service is in a profile that is off, which compose up refuses.
		if err := (Driver{}).Down(ctx, inst); err != nil {
			return err
		}
		data, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		if err := os.WriteFile(file(inst), data, 0o644); err != nil {
			return err
		}
		if spec.Restore != nil {
			return fillVolumes(ctx, inst, spec.Restore)
		}
		return nil
	}
	if spec.Prune {
		return prune(ctx, inst, doc, spec)
	}
	if movesNetwork(inst, doc) {
		// Compose moves such a network under running containers and reconnects
		// them without their aliases, so names stop resolving. Volumes stay.
		fmt.Fprintf(os.Stderr, "holt: %s: its networks move to other subnets; stopping its containers first\n", inst.Name)
		if err := run(ctx, inst, "down", "--remove-orphans"); err != nil {
			return err
		}
	}
	var wrap map[string][]string
	var bin string
	if slices.ContainsFunc(slices.Collect(maps.Values(spec.Secrets)), func(d driver.Delivery) bool { return d.Env }) {
		// The images, which secrets_env needs, come from this file: built or pulled.
		data, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		if err := os.WriteFile(file(inst), data, 0o644); err != nil {
			return err
		}
		if wrap, bin, err = envWraps(ctx, inst, doc, spec.Secrets); err != nil {
			return err
		}
	}
	if err := applySecrets(doc, spec.Secrets, wrap, bin); err != nil {
		return err
	}
	data, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	if err := os.WriteFile(file(inst), data, 0o644); err != nil {
		return err
	}
	if nw := spec.Network; nw != nil {
		var owners []string
		for c, e := range nw.Egress {
			if e.Mode == "allow" {
				owners = append(owners, c)
			}
		}
		if len(nw.Intercept) > 0 {
			owners = append(owners, interceptSvc)
		}
		if nw.Capture != nil {
			owners = append(owners, captureSvc)
		}
		// What it made before failing is recorded all the same, below.
		var terr error
		restart, terr = prepareTrust(ctx, inst, nw)
		// Recorded until done: a failed up must not leave them on the old CA
		// or certificate while the next up finds the files fresh.
		if prev, err := os.ReadFile(pendingRestart(inst)); err == nil {
			restart = append(restart, strings.Fields(string(prev))...)
			slices.Sort(restart)
			restart = slices.Compact(restart)
		}
		// Not one the policy since dropped, nor one whose profile is off.
		svcs, _ := doc["services"].(map[string]any)
		restart = slices.DeleteFunc(restart, func(name string) bool { return svcs[name] == nil })
		if len(restart) > 0 {
			if err := os.WriteFile(pendingRestart(inst), []byte(strings.Join(restart, "\n")+"\n"), 0o644); err != nil {
				return errors.Join(terr, err)
			}
		}
		if terr != nil {
			return terr
		}
		if err := egress.Prepare(registry.InstanceDir(inst.Name), owners); err != nil {
			return err
		}
	}
	if spec.Restore != nil {
		if err := restore(ctx, inst, spec.Restore); err != nil {
			return err
		}
	}
	if spec.Network == nil || spec.Network.Capture == nil {
		// Capture sits on every ingress network, whose subnets change without it;
		// compose would remove it as an orphan only after failing to recreate them.
		if err := removeService(ctx, inst, captureSvc); err != nil {
			return err
		}
	}
	err = run(ctx, inst, "up", "-d", "--build", "--wait", "--remove-orphans")
	// After a failure too: only the file before this one named them.
	if err := errors.Join(err, dropNetworks(ctx, inst, doc, err != nil)); err != nil {
		return err
	}
	if len(restart) > 0 {
		// Unchanged config leaves them running with the CA or certificate they loaded.
		if err := run(ctx, inst, append([]string{"restart"}, restart...)...); err != nil {
			return err
		}
		os.Remove(pendingRestart(inst))
	}
	return nil
}

// lastDoc is what holt reads back of the compose file an instance last ran from.
type lastDoc struct {
	Services map[string]map[string]any `yaml:"services"`
	Networks map[string]map[string]any `yaml:"networks"`
}

// last is the compose file the instance last ran from; empty when there is none.
func last(inst *registry.Instance) lastDoc {
	var old lastDoc
	if data, err := os.ReadFile(file(inst)); err != nil || yaml.Unmarshal(data, &old) != nil {
		return lastDoc{}
	}
	return old
}

// movesNetwork reports whether doc gives a network of the file the instance
// last ran from another subnet, or its first one.
func movesNetwork(inst *registry.Instance, doc map[string]any) bool {
	nets, _ := doc["networks"].(map[string]any)
	for name, was := range last(inst).Networks {
		now, kept := nets[name].(map[string]any)
		if !kept {
			continue
		}
		a, _ := yaml.Marshal(was["ipam"])
		b, _ := yaml.Marshal(now["ipam"])
		if !bytes.Equal(a, b) {
			return true
		}
	}
	return false
}

func pendingRestart(inst *registry.Instance) string {
	return filepath.Join(registry.InstanceDir(inst.Name), "restart-pending")
}

// Watch runs docker compose watch on the instance's file: the develop:
// sections its compose files carry sync or rebuild as their checkouts change.
func Watch(ctx context.Context, inst *registry.Instance, services []string) error {
	if !exists(inst) {
		return fmt.Errorf("%s has no compose file yet: run holt up first", inst.Name)
	}
	cmd := command(ctx, inst, append([]string{"watch", "--no-up"}, services...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// prune writes doc, the instance without what was turned off, and removes
// the containers no longer in it, their sidecars included. --no-recreate
// leaves every other container as it runs, with the config it started with.
func prune(ctx context.Context, inst *registry.Instance, doc map[string]any, spec driver.Spec) error {
	old := last(inst)
	nets, _ := doc["networks"].(map[string]any)
	for name := range nets {
		// Compose stops the containers of a network whose config changed, and --no-start leaves them stopped.
		if was, ok := old.Networks[name]; ok {
			nets[name] = was
		}
	}
	wrap, bin := lastWraps(old)
	if err := applySecrets(doc, spec.Secrets, wrap, bin); err != nil {
		return err
	}
	data, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	if err := os.WriteFile(file(inst), data, 0o644); err != nil {
		return err
	}
	if err := run(ctx, inst, "up", "--no-start", "--no-recreate", "--no-build", "--remove-orphans"); err != nil {
		return err
	}
	return dropNetworks(ctx, inst, doc, false)
}

// dropNetworks removes the instance's networks that doc no longer has, all of
// them without one: up removes orphan containers only, and a network left behind keeps its subnet.
// keepUsed leaves one a container is on: a failed up may not have replaced it.
// shortcut: its subnet may go to another network if the config changes again
// before an up succeeds; holt down clears it.
func dropNetworks(ctx context.Context, inst *registry.Instance, doc map[string]any, keepUsed bool) error {
	nets, _ := doc["networks"].(map[string]any)
	out, err := exec.CommandContext(ctx, "docker", "network", "ls", "--filter", "label=com.docker.compose.project="+Project(inst),
		"--format", `{{.Label "com.docker.compose.network"}} {{.Name}}`).Output()
	if err != nil {
		return fmt.Errorf("docker network ls for %s: %w", inst.Name, dockerErr(err))
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		key, name, ok := strings.Cut(line, " ")
		if _, kept := nets[key]; !ok || kept || key == "default" && doc != nil {
			continue
		}
		// What it linked to the container that went may still run on it.
		ids, _ := exec.CommandContext(ctx, "docker", "ps", "-aq", "--filter", "network="+name, "--filter", "label=com.docker.compose.project="+Project(inst)).Output()
		if keepUsed && len(ids) > 0 {
			continue
		}
		for _, id := range strings.Fields(string(ids)) {
			exec.CommandContext(ctx, "docker", "network", "disconnect", "-f", name, id).Run() // the rm below reports what this leaves
		}
		if out, err := exec.CommandContext(ctx, "docker", "network", "rm", name).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "holt: network %s, no longer used, not removed: %s\n", name, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// Down stops and removes containers; named volumes, and so data, stay.
func (Driver) Down(ctx context.Context, inst *registry.Instance) error {
	if !exists(inst) {
		return nil
	}
	if err := run(ctx, inst, "down", "--remove-orphans"); err != nil {
		return err
	}
	return dropNetworks(ctx, inst, nil, false) // those the file no longer names
}

// Destroy also works with no compose file, from the project's labels, so an
// instance the registry has lost can still be cleaned up. It removes the
// images the instance built, never ones it pulled.
func (Driver) Destroy(ctx context.Context, inst *registry.Instance) error {
	if exists(inst) {
		if err := run(ctx, inst, "down", "--volumes", "--rmi", "local", "--remove-orphans"); err != nil {
			return err
		}
		// Compose removes only the volumes its file names, not those of a component or profile turned off since.
		out, err := exec.CommandContext(ctx, "docker", "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+Project(inst),
			"--filter", "label=dev.holt.state="+registry.StateDir()).Output()
		if err != nil {
			return fmt.Errorf("docker volume ls: %w", dockerErr(err))
		}
		if vols := strings.Fields(string(out)); len(vols) > 0 {
			if err := docker(ctx, append([]string{"volume", "rm", "-f"}, vols...)...); err != nil {
				return err
			}
		}
		return dropNetworks(ctx, inst, nil, false)
	}
	cmd := exec.CommandContext(ctx, "docker", "compose", "-p", Project(inst), "down", "--volumes", "--rmi", "local", "--remove-orphans")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker compose down for %s: %w", inst.Name, err)
	}
	return nil
}

// Instances names every instance that has containers or volumes from this
// state dir's registry, whether or not the registry still knows it.
func (Driver) Instances(ctx context.Context) ([]string, error) {
	filter := "label=dev.holt.state=" + registry.StateDir()
	seen := map[string]bool{}
	for _, args := range [][]string{
		{"ps", "--all", "--filter", filter, "--format", `{{.Label "dev.holt.instance"}}`},
		{"volume", "ls", "--filter", filter, "--format", `{{.Label "dev.holt.instance"}}`},
	} {
		out, err := exec.CommandContext(ctx, "docker", args...).Output()
		if err != nil {
			return nil, fmt.Errorf("docker %s: %w", args[0], dockerErr(err))
		}
		for _, name := range strings.Fields(string(out)) {
			seen[name] = true
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

func (Driver) Status(ctx context.Context, inst *registry.Instance) ([]driver.ServiceStatus, error) {
	if !exists(inst) {
		return nil, nil
	}
	out, err := command(ctx, inst, "ps", "--all", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("docker compose ps: %w", dockerErr(err))
	}
	// One JSON object per line.
	var list []driver.ServiceStatus
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var c struct{ Service, State, Health string }
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, err
		}
		list = append(list, driver.ServiceStatus{Service: c.Service, State: c.State, Health: c.Health})
	}
	return list, sc.Err()
}

// removeService removes svc's containers, which the compose file may no longer name.
func removeService(ctx context.Context, inst *registry.Instance, svc string) error {
	out, err := exec.CommandContext(ctx, "docker", "ps", "-aq", "--filter", "label=com.docker.compose.project="+Project(inst),
		"--filter", "label=com.docker.compose.service="+svc).Output()
	if err != nil {
		return fmt.Errorf("docker ps: %w", dockerErr(err))
	}
	if ids := strings.Fields(string(out)); len(ids) > 0 {
		if out, err := exec.CommandContext(ctx, "docker", append([]string{"rm", "-f"}, ids...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("removing %s: %w: %s", svc, err, out)
		}
	}
	return nil
}

// HasFile: holt has rendered a compose file for inst, so it may hold containers.
func HasFile(inst *registry.Instance) bool { return exists(inst) }

func exists(inst *registry.Instance) bool {
	_, err := os.Stat(file(inst))
	return err == nil
}

func command(ctx context.Context, inst *registry.Instance, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", append([]string{"compose", "-p", Project(inst), "-f", file(inst)}, args...)...)
}

// dockerErr adds docker's stderr to err, which Output() keeps but %w hides:
// without it a stopped daemon reads as a bare "exit status 1".
func dockerErr(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(bytes.TrimSpace(ee.Stderr)) > 0 {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(ee.Stderr))
	}
	return err
}

func run(ctx context.Context, inst *registry.Instance, args ...string) error {
	cmd := command(ctx, inst, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker compose %s for %s: %w", args[0], inst.Name, err)
	}
	return nil
}

// literal escapes $ in values holt rendered, which compose would otherwise
// interpolate: a password abc$def must reach the container whole.
func literal(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = strings.ReplaceAll(v, "$", "$$")
	}
	return out
}
