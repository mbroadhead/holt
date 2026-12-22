// Package envgen renders an instance's env and writes .holt/env.
package envgen

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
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
		{"HOLT_HOST", host(inst)},
		{"PORT", fmt.Sprint(inst.Ports[inst.Self()])},
		{"HOLT_STATE", StateDir(inst, inst.Self())},
	}
	if inst.Workspace != "" {
		out = append(out, Var{"HOLT_WORKSPACE", inst.Workspace}, Var{"HOLT_MEMBER", inst.Member})
	}
	// Each routes: entry's hostname, as HOLT_HOST is the checkout's.
	for _, label := range slices.Sorted(maps.Keys(inst.Routes)) {
		if router.Off() {
			break // nothing serves the name
		}
		out = append(out, Var{"HOLT_ROUTE_" + strings.ToUpper(strings.ReplaceAll(label, "-", "_")), router.RouteHost(inst, label)})
	}
	// A host member with an egress allow list is pointed at its proxy. Advisory:
	// nothing stops a host process from ignoring it.
	if p := inst.Ports["proxy-"+inst.Self()]; p != 0 {
		url := fmt.Sprintf("http://127.0.0.1:%d", p)
		none := "localhost,127.0.0.1,.localhost"
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			out = append(out, Var{k, url})
		}
		out = append(out, Var{"NO_PROXY", none}, Var{"no_proxy", none})
	}
	for _, s := range svcs {
		add, err := render(s.Name, s.Env, preset.EnvDrop, ServiceVars(inst, s.Name, s.Version))
		if err != nil {
			return nil, err
		}
		out = append(out, add...)
	}
	add, err := render("preset "+preset.Name, preset.Env, nil, vars(inst, inst.Ports[inst.Self()], ""))
	if err != nil {
		return nil, err
	}
	out = append(out, add...)
	if inst.Member != "" {
		v := Data(inst, svcs)
		v.Port = inst.Ports[inst.Member]
		add, err = render("member "+inst.Member, inst.Members[inst.Member].Env, nil, v)
		out = append(out, add...)
		out = append(out, outputPorts(inst, inst.Member)...)
		wired := WireEnv(inst, inst.Member, false)
		for _, k := range slices.Sorted(maps.Keys(wired)) {
			out = append(out, Var{k, wired[k]})
		}
		if m := inst.Members[inst.Member]; m.Component != "" || inst.Scoped {
			out = append(out, Var{"HOLT_COMPONENT", inst.Member})
		}
	}
	return out, err
}

// StateDir is where a member's processes keep what they make at run time
// (queues, uploads, caches): one per instance and member, deleted with the
// instance.
func StateDir(inst *registry.Instance, member string) string {
	return filepath.Join(registry.InstanceDir(inst.Name), "state", member)
}

// ServiceVars is what a service's templates see: its port and version, and
// the instance's own database prefix when the service is shared.
func ServiceVars(inst *registry.Instance, name, version string) catalog.Vars {
	v := vars(inst, inst.Ports[name], version)
	if s, err := catalog.Get(name); err == nil && len(s.Compose.ExtraPorts) > 0 {
		v.Ports = map[string]int{}
		for n := range s.Compose.ExtraPorts {
			v.Ports[n] = inst.Ports[catalog.ExtraKey(name, n)]
		}
	}
	if inst.Shared[name] != "" {
		v.Database = registry.DBPrefix(inst.Name)
	}
	return v
}

func vars(inst *registry.Instance, port int, version string) catalog.Vars {
	return catalog.Vars{Port: port, Version: version, Project: inst.Project, Instance: inst.Name, Database: inst.Project, Host: host(inst)}
}

// host is the instance's hostname; with routing off, localhost, where its ports answer.
func host(inst *registry.Instance) string {
	if router.Off() {
		return "localhost"
	}
	return router.Host(inst)
}

// Data is what workspace templates see: every service and member of the
// instance, reachable from the host and from inside its containers.
func Data(inst *registry.Instance, svcs []catalog.Resolved) catalog.Vars {
	v := vars(inst, 0, "")
	v.Services = map[string]catalog.Endpoint{}
	for _, s := range svcs {
		p := inst.Ports[s.Name]
		internal := fmt.Sprintf("%s:%d", s.Name, s.Compose.ContainerPort)
		if inst.Shared[s.Name] != "" || inst.Drivers[s.Name] == "native" { // outside this compose project, reached through the host
			internal = fmt.Sprintf("host.docker.internal:%d", p)
		}
		v.Services[s.Name] = catalog.Endpoint{Port: p, URL: fmt.Sprintf("127.0.0.1:%d", p), Internal: internal}
	}
	for name, targets := range inst.Compose {
		if len(targets) == 0 {
			continue
		}
		p := inst.Ports[name]
		v.Services[name] = catalog.Endpoint{Port: p, URL: fmt.Sprintf("127.0.0.1:%d", p), Internal: fmt.Sprintf("%s:%d", name, targets[0])}
	}
	v.Profiles = map[string]bool{}
	for _, p := range inst.Profiles {
		v.Profiles[p] = true
	}
	v.Members = map[string]catalog.Endpoint{}
	for name, m := range inst.Members {
		p := inst.Ports[name]
		e := catalog.Endpoint{Port: p, Host: inst.Hosts[name], URL: fmt.Sprintf("http://127.0.0.1:%d", p),
			// A host process, as seen from a container.
			Internal: fmt.Sprintf("host.docker.internal:%d", p)}
		if m.AppPort != 0 {
			e.Internal = fmt.Sprintf("%s:%d", name, m.AppPort)
		}
		v.Members[name] = e
	}
	return v
}

// Render fills a set of templates with v, for compose apps' env.
func Render(owner string, env map[string]string, v catalog.Vars) (map[string]string, error) {
	list, err := render(owner, env, nil, v)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, kv := range list {
		out[kv.Key] = kv.Value
	}
	return out, nil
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

// Write puts the dotenv form of one instance's env in
// <root>/.holt/instances/<instance>.env, and makes .holt/env, the file mise
// loads, a symlink to it: always when own (the checkout's own instance, as
// a worktree's branch instance is), else only when nothing else is focused.
// One checkout can serve several instances, and focus picks the one its
// shells see. A .gitignore of "*" keeps the directory out of git without
// touching the repo's own files.
func Write(root, instance string, vars []Var, own bool) error {
	dir := dotDir(root)
	if err := os.MkdirAll(filepath.Join(dir, "instances"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), 0o644); err != nil {
		return err
	}
	out, _ := Format(vars, "dotenv")
	if err := os.WriteFile(InstanceFile(root, instance), []byte(out), 0o644); err != nil {
		return err
	}
	if cur := Focused(root); !own && cur != "" && cur != instance {
		if _, err := os.Stat(InstanceFile(root, cur)); err == nil {
			return nil
		}
	}
	return Focus(root, instance)
}

// dotDir is the checkout's .holt, or .holt-<setup> for a named setup, so a
// setup's env never takes the place of the one the checkout's shells load.
func dotDir(root string) string {
	if s := registry.Setup(); s != "" {
		return filepath.Join(root, ".holt-"+s)
	}
	return filepath.Join(root, ".holt")
}

// InstanceFile is where Write puts an instance's env in a checkout.
func InstanceFile(root, instance string) string {
	return filepath.Join(dotDir(root), "instances", instance+".env")
}

// Focused is the instance <root>/.holt/env points at; "" when it is missing
// or a plain file, as holt before per-instance files wrote it.
func Focused(root string) string {
	target, err := os.Readlink(filepath.Join(dotDir(root), "env"))
	if err != nil {
		return ""
	}
	name, ok := strings.CutSuffix(filepath.Base(target), ".env")
	if !ok || filepath.Base(filepath.Dir(target)) != "instances" {
		return ""
	}
	return name
}

// Focus points <root>/.holt/env at an instance's file, which must exist.
func Focus(root, instance string) error {
	if _, err := os.Stat(InstanceFile(root, instance)); err != nil {
		return fmt.Errorf("%s has no env for %s: run holt up for it first", root, instance)
	}
	link := filepath.Join(dotDir(root), "env")
	tmp := link + ".tmp"
	os.Remove(tmp)
	if err := os.Symlink(filepath.Join("instances", instance+".env"), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

// Unwrite removes an instance's env from a checkout. When .holt/env pointed
// at it, focus moves to another instance's file there; with none left, the
// .holt dir goes, a plain .holt/env from an older holt included.
func Unwrite(root, instance string) error {
	if err := os.Remove(InstanceFile(root, instance)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rest, _ := filepath.Glob(filepath.Join(dotDir(root), "instances", "*.env"))
	if len(rest) == 0 {
		dir := dotDir(root)
		// run/ holds the checkout locks of running processes: removing a held
		// one's file would let a second copy lock a new one.
		if _, err := os.Stat(filepath.Join(dir, "run")); err == nil {
			os.Remove(filepath.Join(dir, "env"))
			return os.RemoveAll(filepath.Join(dir, "instances"))
		}
		return os.RemoveAll(dir)
	}
	if cur := Focused(root); cur == "" || cur == instance {
		slices.Sort(rest)
		return Focus(root, strings.TrimSuffix(filepath.Base(rest[0]), ".env"))
	}
	return nil
}

// Format renders vars as sh (export lines), dotenv or json.
func Format(vars []Var, format string) (string, error) {
	var b strings.Builder
	switch format {
	case "dotenv":
		for _, v := range vars {
			fmt.Fprintf(&b, "%s=%s\n", v.Key, dotenvQuote(v.Value))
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

var bare = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// quote single-quotes every value but those a shell reads as one plain word:
// & ; | ( ) < > * ? and the like would run or glob under eval "$(holt env)".
func quote(s string) string {
	if bare.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// dotenvQuote quotes only what a dotenv parser would split: readers such as
// docker run --env-file keep quotes in the value, so a URL's ? or & stays bare.
func dotenvQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"$`\\#") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Environ is os.Environ with vars laid over it. A key vars sets is dropped
// from the inherited env: execve keeps duplicates, and getenv reads the first.
func Environ(vars []Var) []string {
	set := map[string]bool{}
	for _, v := range vars {
		set[v.Key] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !set[k] {
			env = append(env, kv)
		}
	}
	for _, v := range vars {
		env = append(env, v.Key+"="+v.Value)
	}
	return env
}
