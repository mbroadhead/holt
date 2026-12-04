// Package envgen renders an instance's env and writes .holt/env.
package envgen

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

type Var struct{ Key, Value string }

// Build is HOLT_INSTANCE, HOLT_PROJECT, HOLT_HOST and PORT, then each service's
// env in name order without the preset's env_drop keys, then the preset's env.
func Build(inst *registry.Instance, svcs []catalog.Resolved, preset catalog.Preset) ([]Var, error) {
	out := []Var{
		{"HOLT_INSTANCE", inst.Name},
		{"HOLT_PROJECT", inst.Project},
		{"HOLT_HOST", router.Host(inst)},
		{"PORT", fmt.Sprint(inst.Ports["web"])},
	}
	for _, s := range svcs {
		add, err := render(s.Name, s.Env, preset.EnvDrop, vars(inst, inst.Ports[s.Name], s.Version))
		if err != nil {
			return nil, err
		}
		out = append(out, add...)
	}
	add, err := render("preset "+preset.Name, preset.Env, nil, vars(inst, inst.Ports["web"], ""))
	return append(out, add...), err
}

func vars(inst *registry.Instance, port int, version string) catalog.Vars {
	return catalog.Vars{Port: port, Version: version, Project: inst.Project, Instance: inst.Name, Host: router.Host(inst)}
}

func render(owner string, env map[string]string, drop []string, v catalog.Vars) ([]Var, error) {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []Var
	for _, k := range keys {
		if slices.Contains(drop, k) {
			continue
		}
		val, err := catalog.Render(env[k], v)
		if err != nil {
			return nil, fmt.Errorf("%s env %s: %w", owner, k, err)
		}
		out = append(out, Var{k, val})
	}
	return out, nil
}

// Write puts the dotenv form in <root>/.holt/env. A .gitignore of "*" beside it
// keeps the directory out of git without touching the repo's own files.
func Write(root string, vars []Var) error {
	dir := filepath.Join(root, ".holt")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), 0o644); err != nil {
		return err
	}
	out, _ := Format(vars, "dotenv")
	return os.WriteFile(filepath.Join(dir, "env"), []byte(out), 0o644)
}

// Format renders vars as sh (export lines), dotenv or json.
func Format(vars []Var, format string) (string, error) {
	var b strings.Builder
	switch format {
	case "dotenv":
		for _, v := range vars {
			fmt.Fprintf(&b, "%s=%s\n", v.Key, quote(v.Value))
		}
	case "sh":
		for _, v := range vars {
			fmt.Fprintf(&b, "export %s=%s\n", v.Key, quote(v.Value))
		}
	case "json":
		m := map[string]string{}
		for _, v := range vars {
			m[v.Key] = v.Value
		}
		out, _ := json.MarshalIndent(m, "", "  ")
		b.Write(append(out, '\n'))
	default:
		return "", fmt.Errorf("unknown format %q (sh, dotenv, json)", format)
	}
	return b.String(), nil
}

// quote single-quotes values that a shell or dotenv parser would split.
func quote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"$`\\#") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Environ is os.Environ with vars laid over it.
func Environ(vars []Var) []string {
	env := os.Environ()
	for _, v := range vars {
		env = append(env, v.Key+"="+v.Value)
	}
	return env
}
