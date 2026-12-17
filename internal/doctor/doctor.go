// Package doctor checks what holt depends on and says how to fix what is wrong.
package doctor

import (
	"context"
	"crypto/sha1"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/driver/native"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
	"github.com/mbroadhead/holt/internal/router/caddy"
)

type Status string

const (
	OK   Status = "ok"
	Warn Status = "warn"
	Fail Status = "fail"
)

type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Run makes every check. dir is the current directory: a checkout adds the
// check that its shell loads .holt/env.
func Run(ctx context.Context, dir string) []Check {
	checks := []Check{
		tool("git", "git", []string{"--version"}, "install git"),
		dockerEngine(ctx),
		tool("docker compose", "docker", []string{"compose", "version", "--short"},
			byOS("install Docker Desktop or OrbStack; holt needs Compose v2 (docker compose)",
				"install Docker Engine with the Compose v2 plugin (docker compose): https://docs.docker.com/engine/install/")),
	}
	if router.Off() {
		checks = append(checks, Check{"router", OK, "off (HOLT_ROUTER=off, or a named setup): apps answer on localhost:<port>", ""})
	} else {
		checks = append(checks,
			tool("caddy", "caddy", []string{"version"}, byOS("mise use -g caddy, or brew install caddy",
				"mise use -g caddy, or your distribution's caddy package (dnf install caddy, apt install caddy)")),
			routerCheck(ctx),
			httpsCheck(ctx),
			localhostDNS(ctx),
		)
	}
	if s := registry.Setup(); s != "" {
		checks = append(checks, Check{"setup", OK, fmt.Sprintf("%s: state in %s, config in %s", s, registry.StateDir(), config.Dir()), ""})
	}
	checks = append(checks, stale()...)
	// A named setup's env is not for the checkout's shells: they load .holt/env.
	if c, ok := envLoaded(ctx, dir); ok && registry.Setup() == "" {
		checks = append(checks, c)
	}
	return append(checks, nativeTools(dir)...)
}

// nativeTools checks that mise has installed what the checkout's native
// services run from.
func nativeTools(dir string) []Check {
	plan, err := orchestrator.Resolve(dir)
	if err != nil {
		return nil
	}
	var out []Check
	for _, s := range plan.Services {
		if s.Driver != "native" {
			continue
		}
		name := "native " + s.Name
		bin, err := native.Bin(s.Native.Tool, s.Version)
		if err != nil {
			out = append(out, Check{name, Fail, s.Native.Tool + " " + s.Version + " is not installed", "mise install " + s.Native.Tool + "@" + s.Version})
			continue
		}
		out = append(out, Check{name, OK, bin, ""})
	}
	return out
}

func tool(name, bin string, args []string, fix string) Check {
	path, err := exec.LookPath(bin)
	if err != nil {
		return Check{name, Fail, bin + " is not on PATH", fix}
	}
	out, err := exec.Command(path, args...).CombinedOutput()
	if err != nil {
		return Check{name, Fail, strings.TrimSpace(string(out)), fix}
	}
	return Check{name, OK, firstLine(string(out)), ""}
}

func dockerEngine(ctx context.Context) Check {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}} ({{.Server.Platform.Name}})").CombinedOutput()
	if err != nil {
		return Check{"docker engine", Fail, firstLine(string(out)), byOS("start Docker Desktop or OrbStack",
			"start Docker (sudo systemctl enable --now docker) and join the docker group (sudo usermod -aG docker $USER)")}
	}
	return Check{"docker engine", OK, strings.TrimSpace(string(out)), ""}
}

// httpsCheck reports whether the router serves HTTPS and whether its root
// certificate is in the system keychain, where browsers look.
func httpsCheck(ctx context.Context) Check {
	if _, err := caddy.Port(ctx); errors.As(err, new(caddy.ForeignError)) {
		return Check{"https", Warn, "the router belongs to another state dir (see the router check)", ""}
	}
	if !caddy.Running(ctx) {
		return Check{"https", OK, "router not running; it serves HTTPS on 443 (else 8443 or 9443) once up", ""}
	}
	port := caddy.TLSPort(ctx)
	if port == 0 {
		return Check{"https", Warn, "the router serves no HTTPS: 443, 8443 and 9443 were taken", "free one, then holt router up"}
	}
	pem, err := os.ReadFile(caddy.RootCert())
	if err != nil {
		return Check{"https", Warn, fmt.Sprintf("on port %d; its root certificate is not written yet", port), "open any https://<name>.localhost once, then run holt doctor again"}
	}
	if !trusted(ctx, pem) {
		return Check{"https", Warn, fmt.Sprintf("on port %d, but browsers will not trust it", port), "holt router trust (asks for your password)"}
	}
	return Check{"https", OK, fmt.Sprintf("on port %d, root trusted", port), ""}
}

// trusted looks for the certificate's SHA-1 among the System keychain's, where caddy trust puts it.
func trusted(ctx context.Context, data []byte) bool {
	block, _ := pemDecode(data)
	if block == nil {
		return false
	}
	sum := fmt.Sprintf("%X", sha1.Sum(block))
	out, err := exec.CommandContext(ctx, "security", "find-certificate", "-a", "-Z", "/Library/Keychains/System.keychain").Output()
	return err == nil && strings.Contains(string(out), sum)
}

func pemDecode(data []byte) ([]byte, error) {
	b, _ := pem.Decode(data)
	if b == nil {
		return nil, fmt.Errorf("not PEM")
	}
	return b.Bytes, nil
}

func routerCheck(ctx context.Context) Check {
	port, err := caddy.Port(ctx)
	var foreign caddy.ForeignError
	switch {
	case err == nil && port == 80:
		return Check{"router", OK, "running on port 80", ""}
	case err == nil:
		return Check{"router", Warn, fmt.Sprintf("running on port %d, so URLs carry :%d", port, port),
			"free port 80, then holt router down && holt router up"}
	case errors.As(err, &foreign):
		return Check{"router", Warn, err.Error(), foreignFix(foreign)}
	case !errors.Is(err, router.ErrDown):
		return Check{"router", Fail, err.Error(), "stop the program on " + caddy.Admin + "; holt needs that admin port"}
	case caddy.Usable(80):
		return Check{"router", OK, "not running; port 80 is free for it", ""}
	case caddy.Usable(8080):
		return Check{"router", Warn, "not running; port 80 is not usable, so it would use 8080", port80Fix()}
	default:
		return Check{"router", Fail, "not running; ports 80 and 8080 are both unusable", port80Fix()}
	}
}

// byOS picks a fix for macOS or for Linux.
func byOS(mac, linux string) string {
	if runtime.GOOS == "linux" {
		return linux
	}
	return mac
}

func port80Fix() string {
	if runtime.GOOS == "linux" {
		return "sudo sysctl -w net.ipv4.ip_unprivileged_port_start=80 (persist it in /etc/sysctl.d), or free port 80"
	}
	return "free port 80: lsof -nP -iTCP:80 -sTCP:LISTEN shows what holds it"
}

// localhostDNS checks that a two-level *.localhost name, as a worktree's
// host is, resolves to loopback through the system resolver.
func localhostDNS(ctx context.Context) Check {
	const name = "holt-doctor.check.localhost"
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(ctx, name)
	if err != nil {
		return Check{"*.localhost DNS", Fail, err.Error(),
			"browsers still resolve *.localhost; for command-line tools add 127.0.0.1 lines to /etc/hosts per host, or use a resolver that answers *.localhost (systemd-resolved does)"}
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip == nil || !ip.IsLoopback() {
			return Check{"*.localhost DNS", Fail, name + " resolves to " + a + ", not loopback",
				"remove the DNS entry or search domain that answers *.localhost"}
		}
	}
	return Check{"*.localhost DNS", OK, name + " -> " + strings.Join(addrs, ", "), ""}
}

// stale finds registry entries whose checkout directory is gone.
func stale() []Check {
	reg, err := registry.Read()
	if err != nil {
		return []Check{{"registry", Fail, err.Error(), "check " + registry.StateDir()}}
	}
	gone := orchestrator.Stale(reg)
	if len(gone) == 0 {
		return []Check{{"registry", OK, fmt.Sprintf("%d instances, none stale", len(reg.Instances)), ""}}
	}
	var out []Check
	for _, inst := range gone {
		out = append(out, Check{"registry", Warn,
			fmt.Sprintf("%s: checkout %s is gone, but its ports and data are kept", inst.Name, inst.Root),
			"holt prune shows what it would remove; holt prune --yes removes it"})
	}
	return out
}

// envLoaded checks, inside an instance's checkout, that mise loads .holt/env,
// so every shell and agent there sees the instance's env without holt exec.
func envLoaded(ctx context.Context, dir string) (Check, bool) {
	reg, err := registry.Read()
	if err != nil {
		return Check{}, false
	}
	var inst *registry.Instance
	for _, i := range reg.Instances {
		if dir == i.Root || strings.HasPrefix(dir, i.Root+string(os.PathSeparator)) {
			inst = i
		}
	}
	if inst == nil {
		return Check{}, false
	}
	const fix = "add to mise.toml (or mise.local.toml):\n  [env]\n  _.file = \".holt/env\""
	if _, err := exec.LookPath("mise"); err != nil {
		return Check{"env loading", Warn, "mise is not on PATH; use holt exec or holt env", fix}, true
	}
	cmd := exec.CommandContext(ctx, "mise", "env", "--json")
	cmd.Dir = inst.Root
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), `"HOLT_INSTANCE": "`+inst.Name+`"`) {
		return Check{"env loading", Warn, "mise does not load .holt/env in " + inst.Root, fix}, true
	}
	return Check{"env loading", OK, "mise loads .holt/env for " + inst.Name, ""}, true
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// foreignFix: only one router can hold port 80, so this state dir either
// shares the running one or that one stops first.
func foreignFix(e caddy.ForeignError) string {
	if e.Owner == "" {
		return "unset HOLT_STATE_DIR to use it, or stop it first with holt router down from the default state dir"
	}
	return fmt.Sprintf("use that state dir (HOLT_STATE_DIR=%s), or stop its router first: HOLT_STATE_DIR=%s holt router down", e.Owner, e.Owner)
}

// Instances flags, from holt status --all's overview, what is likely left
// over: an idle instance, a project instance a workspace instance supersedes,
// and a route of a running instance that nothing serves (it answers 502).
func Instances(ov orchestrator.Overview) []Check {
	var out []Check
	for _, g := range ov.Groups {
		for _, oi := range g.Instances {
			inst := oi.Instance
			left := "holt destroy --instance " + inst.Name + " removes it and its data; holt down --instance " + inst.Name + " only stops it"
			switch {
			case oi.Idle && len(oi.RunsIn) > 0:
				out = append(out, Check{"instance " + inst.Name, Warn,
					"up, but nothing runs; its checkout runs in " + strings.Join(oi.RunsIn, ", "), left})
				continue
			case oi.Idle:
				out = append(out, Check{"instance " + inst.Name, Warn, "up, but no container runs and nothing serves its ports", left})
				continue
			case len(oi.RunsIn) > 0:
				out = append(out, Check{"instance " + inst.Name, Warn,
					"its checkout also runs in " + strings.Join(oi.RunsIn, ", "), "if it is left over: " + left})
			}
			for _, k := range orchestrator.HostKeys(inst) {
				if oi.Hosts[k] != orchestrator.HostStopped || inst.Ports[k] == 0 {
					continue
				}
				out = append(out, Check{"route " + inst.Name + " " + k, Warn,
					fmt.Sprintf("nothing listens on port %d, so its URL answers 502", inst.Ports[k]),
					"holt start in " + memberRoot(inst, k) + ", or holt status --all to see what runs"})
			}
		}
	}
	if len(out) == 0 {
		return []Check{{"instances", OK, "every instance that is up serves its ports", ""}}
	}
	return out
}

// memberRoot is the checkout that serves inst's port key.
func memberRoot(inst *registry.Instance, key string) string {
	if m, ok := inst.Members[key]; ok && m.Checkout != "" {
		return m.Checkout
	}
	return inst.Root
}
