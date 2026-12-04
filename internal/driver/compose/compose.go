// Package compose runs services with docker compose, one project per instance,
// from a compose.yml it renders into the instance's state dir.
package compose

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

type Driver struct{}

func (Driver) Name() string { return "compose" }

// Project is the Compose project name for an instance.
func Project(inst *registry.Instance) string { return "holt-" + inst.Name }

func file(inst *registry.Instance) string {
	return filepath.Join(registry.InstanceDir(inst.Name), "compose.yml")
}

// Render builds the compose file. Ports bind to loopback only.
func Render(inst *registry.Instance, svcs []catalog.Resolved) ([]byte, error) {
	labels := map[string]string{
		"dev.holt.project":  inst.Project,
		"dev.holt.instance": inst.Name,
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
		svc := map[string]any{
			"image":  image,
			"ports":  []string{fmt.Sprintf("127.0.0.1:%d:%d", inst.Ports[s.Name], s.Compose.ContainerPort)},
			"labels": svcLabels,
		}
		if len(s.Compose.Env) > 0 {
			svc["environment"] = s.Compose.Env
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
	doc := map[string]any{"name": Project(inst), "services": services}
	if len(volumes) > 0 {
		doc["volumes"] = volumes
	}
	return yaml.Marshal(doc)
}

func (Driver) Up(ctx context.Context, inst *registry.Instance, svcs []catalog.Resolved) error {
	data, err := Render(inst, svcs)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(registry.InstanceDir(inst.Name), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(file(inst), data, 0o644); err != nil {
		return err
	}
	return run(ctx, inst, "up", "-d", "--wait", "--remove-orphans")
}

// Down stops and removes containers; named volumes, and so data, stay.
func (Driver) Down(ctx context.Context, inst *registry.Instance) error {
	if !exists(inst) {
		return nil
	}
	return run(ctx, inst, "down", "--remove-orphans")
}

func (Driver) Destroy(ctx context.Context, inst *registry.Instance) error {
	if !exists(inst) {
		return nil
	}
	return run(ctx, inst, "down", "--volumes", "--remove-orphans")
}

func (Driver) Status(ctx context.Context, inst *registry.Instance) ([]driver.ServiceStatus, error) {
	if !exists(inst) {
		return nil, nil
	}
	out, err := command(ctx, inst, "ps", "--all", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("docker compose ps: %w", err)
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

func exists(inst *registry.Instance) bool {
	_, err := os.Stat(file(inst))
	return err == nil
}

func command(ctx context.Context, inst *registry.Instance, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", append([]string{"compose", "-p", Project(inst), "-f", file(inst)}, args...)...)
}

func run(ctx context.Context, inst *registry.Instance, args ...string) error {
	cmd := command(ctx, inst, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker compose %s for %s: %w", args[0], inst.Name, err)
	}
	return nil
}
