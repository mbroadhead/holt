// Package native runs services as host processes from mise-installed tools:
// no containers, so an instance runs with Docker stopped. Each service keeps
// its data in the instance's state dir, and a pidfile and log beside it.
package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/registry"
)

type Driver struct{}

func (Driver) Name() string { return "native" }

func dataDir(inst string, svc string) string {
	return filepath.Join(registry.InstanceDir(inst), "data", svc)
}
func runDir(inst string) string { return filepath.Join(registry.InstanceDir(inst), "native") }
func pidFile(inst, svc string) string {
	return filepath.Join(runDir(inst), svc+".pid")
}
func logFile(inst, svc string) string {
	return filepath.Join(runDir(inst), svc+".log")
}
func snapDir(name string) string { return filepath.Join(registry.StateDir(), "snapshots", name) }

// Bin is the bin dir of tool at version, as mise installed it.
var Bin = func(tool, version string) (string, error) {
	out, err := exec.Command("mise", "where", tool+"@"+version).Output()
	dir := strings.TrimSpace(string(out))
	if err != nil || dir == "" {
		return "", fmt.Errorf("%s %s is not installed: mise install %s@%s", tool, version, tool, version)
	}
	return filepath.Join(dir, "bin"), nil
}

// proc is one service as the driver runs it: its commands rendered.
type proc struct {
	svc        catalog.Resolved
	vars       catalog.Vars
	env        []string // the process's whole environment
	data, pid  string
	log        string
	run, init  string
	health     string
	stopSignal syscall.Signal
}

func prepare(inst *registry.Instance, s catalog.Resolved) (*proc, error) {
	if s.Native.Run == "" {
		return nil, fmt.Errorf("the catalog has no native way to run %s", s.Name)
	}
	bin, err := Bin(s.Native.Tool, s.Version)
	if err != nil {
		return nil, err
	}
	p := &proc{svc: s, data: dataDir(inst.Name, s.Name), pid: pidFile(inst.Name, s.Name), log: logFile(inst.Name, s.Name)}
	p.vars = envgen.ServiceVars(inst, s.Name, s.Version)
	p.vars.Data = p.data
	if p.run, err = catalog.Render(s.Native.Run, p.vars); err != nil {
		return nil, err
	}
	if p.init, err = catalog.Render(s.Native.Init, p.vars); err != nil {
		return nil, err
	}
	if p.health, err = catalog.Render(s.Health, p.vars); err != nil {
		return nil, err
	}
	if p.stopSignal, err = signal(s.Native.Stop); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Name, err)
	}
	p.env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for k, v := range s.Env { // PGHOST and the like, so health checks and shells find the server
		val, err := catalog.Render(v, p.vars)
		if err != nil {
			return nil, err
		}
		p.env = append(p.env, k+"="+val)
	}
	return p, nil
}

func signal(name string) (syscall.Signal, error) {
	switch name {
	case "", "TERM":
		return syscall.SIGTERM, nil
	case "INT":
		return syscall.SIGINT, nil
	case "QUIT":
		return syscall.SIGQUIT, nil
	}
	return 0, fmt.Errorf("stop signal %q: use INT, TERM or QUIT", name)
}

func (p *proc) sh(ctx context.Context, script string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = p.env, p.data, out, out
	return cmd.Run()
}

func (p *proc) healthy(ctx context.Context) bool {
	return p.health == "" || p.sh(ctx, p.health, io.Discard) == nil
}

// pidOf is the pid the pidfile names, if that process is alive.
// shortcut: a reused pid reads as alive; check the process's start time if that bites.
func pidOf(file string) (int, bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	err = syscall.Kill(pid, 0)
	return pid, err == nil || errors.Is(err, syscall.EPERM)
}

func empty(dir string) bool {
	ents, err := os.ReadDir(dir)
	return err != nil || len(ents) == 0
}

// start runs the service unless it already runs, and waits for its health.
func (p *proc) start(ctx context.Context, restoreFrom string) error {
	if _, alive := pidOf(p.pid); alive {
		return p.wait(ctx, nil)
	}
	if err := os.MkdirAll(filepath.Dir(p.pid), 0o755); err != nil {
		return err
	}
	log, err := os.OpenFile(p.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()
	if empty(p.data) {
		if restoreFrom != "" {
			if err := clone(ctx, restoreFrom, p.data); err != nil {
				return err
			}
		} else {
			if err := os.MkdirAll(p.data, 0o700); err != nil {
				return err
			}
			if p.init != "" {
				if err := p.sh(ctx, p.init, log); err != nil {
					// Emptied so the next up runs init again.
					os.RemoveAll(p.data)
					return fmt.Errorf("%s init failed (log: %s): %w", p.svc.Name, p.log, err)
				}
			}
		}
	}
	cmd := exec.Command("sh", "-c", "exec "+p.run)
	cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = p.env, p.data, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlives holt, and a terminal's ^C
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := os.WriteFile(p.pid, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o644); err != nil {
		cmd.Process.Kill()
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return p.wait(ctx, exited)
}

func (p *proc) wait(ctx context.Context, exited <-chan error) error {
	deadline := time.Now().Add(60 * time.Second)
	for {
		if p.healthy(ctx) {
			return nil
		}
		select {
		case err := <-exited:
			os.Remove(p.pid)
			return fmt.Errorf("%s exited while starting (%v); see %s", p.svc.Name, err, p.log)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is not healthy after 60s; see %s", p.svc.Name, p.log)
		}
	}
}

// stop signals the service's process, then kills its group if it lingers.
func stop(inst, svc string) error {
	file := pidFile(inst, svc)
	pid, alive := pidOf(file)
	if alive {
		sig := syscall.SIGTERM
		if s, err := catalog.Get(svc); err == nil {
			if got, err := signal(s.Native.Stop); err == nil {
				sig = got
			}
		}
		syscall.Kill(pid, sig)
		deadline := time.Now().Add(20 * time.Second)
		for _, alive = pidOf(file); alive && time.Now().Before(deadline); _, alive = pidOf(file) {
			time.Sleep(100 * time.Millisecond)
		}
		if alive {
			syscall.Kill(-pid, syscall.SIGKILL) // setsid made it a group leader
		}
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// running names the services that have a pidfile.
func running(inst string) []string {
	files, _ := filepath.Glob(filepath.Join(runDir(inst), "*.pid"))
	var out []string
	for _, f := range files {
		out = append(out, strings.TrimSuffix(filepath.Base(f), ".pid"))
	}
	return out
}

func (Driver) Up(ctx context.Context, inst *registry.Instance, spec driver.Spec) error {
	if len(spec.Apps) > 0 || len(spec.Files) > 0 || spec.Network != nil {
		return errors.New("the native driver runs catalog services only")
	}
	if spec.Prune {
		for _, svc := range running(inst.Name) {
			if !slices.ContainsFunc(spec.Services, func(s catalog.Resolved) bool { return s.Name == svc }) {
				if err := stop(inst.Name, svc); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, s := range spec.Services {
		p, err := prepare(inst, s)
		if err != nil {
			return err
		}
		from := ""
		if spec.Restore != nil && slices.Contains(spec.Restore.Services, s.Name) {
			from = filepath.Join(snapDir(spec.Restore.Name), s.Name)
		}
		if err := p.start(ctx, from); err != nil {
			return err
		}
	}
	return nil
}

// Down stops every service; data stays.
func (Driver) Down(ctx context.Context, inst *registry.Instance) error {
	var errs []error
	for _, svc := range running(inst.Name) {
		errs = append(errs, stop(inst.Name, svc))
	}
	return errors.Join(errs...)
}

func (d Driver) Destroy(ctx context.Context, inst *registry.Instance) error {
	if err := d.Down(ctx, inst); err != nil {
		return err
	}
	for _, dir := range []string{filepath.Join(registry.InstanceDir(inst.Name), "data"), runDir(inst.Name)} {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}

func (Driver) Status(ctx context.Context, inst *registry.Instance) ([]driver.ServiceStatus, error) {
	var out []driver.ServiceStatus
	svcs := running(inst.Name)
	ents, _ := os.ReadDir(filepath.Join(registry.InstanceDir(inst.Name), "data"))
	for _, e := range ents { // stopped by down: data, no pidfile
		svcs = append(svcs, e.Name())
	}
	slices.Sort(svcs)
	for _, svc := range slices.Compact(svcs) {
		st := driver.ServiceStatus{Service: svc, State: "exited"}
		if _, alive := pidOf(pidFile(inst.Name, svc)); alive {
			st.State, st.Health = "running", "unhealthy"
			if s, err := catalog.Resolve(map[string]string{svc: inst.Services[svc]}); err == nil && len(s) == 1 {
				if p, err := prepare(inst, s[0]); err == nil && p.healthy(ctx) {
					st.Health = "healthy"
				}
			}
		}
		out = append(out, st)
	}
	return out, nil
}

// Instances names every instance with native data or processes.
func (Driver) Instances(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	for _, pat := range []string{"*/native/*.pid", "*/data/*"} {
		files, err := filepath.Glob(filepath.Join(registry.StateDir(), "instances", pat))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			seen[filepath.Base(filepath.Dir(filepath.Dir(f)))] = true
		}
	}
	return slices.Sorted(func(yield func(string) bool) {
		for n := range seen {
			if !yield(n) {
				return
			}
		}
	}), nil
}

// clone copies a data dir, sharing blocks where the filesystem can: APFS
// clonefile on macOS, reflinks on Linux, a plain copy otherwise.
func clone(ctx context.Context, from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if err := os.RemoveAll(to); err != nil {
		return err
	}
	args := [][]string{{"-Rp", from, to}}
	if runtime.GOOS == "darwin" {
		args = [][]string{{"-c", "-Rp", from, to}, args[0]}
	} else {
		args = [][]string{{"-a", "--reflink=auto", from, to}, args[0]}
	}
	var err error
	for _, a := range args {
		var out []byte
		if out, err = exec.CommandContext(ctx, "cp", a...).CombinedOutput(); err == nil {
			return os.Chmod(to, 0o700)
		}
		err = fmt.Errorf("cp %s: %v: %s", strings.Join(a, " "), err, out)
		os.RemoveAll(to)
	}
	return err
}

// Snapshot stops each service that keeps data, copies its data dir into the
// snapshot, and starts it again if it ran.
func (Driver) Snapshot(ctx context.Context, inst *registry.Instance, name string, services []string) ([]string, error) {
	var copied []string
	for _, svc := range services {
		data := dataDir(inst.Name, svc)
		_, wasUp := pidOf(pidFile(inst.Name, svc))
		if wasUp { // before the empty check: redis writes its data as it stops
			if err := stop(inst.Name, svc); err != nil {
				return copied, err
			}
		}
		var err error
		keeps := !empty(data)
		if keeps {
			err = clone(ctx, data, filepath.Join(snapDir(name), svc))
		}
		if wasUp {
			s, rerr := catalog.Resolve(map[string]string{svc: inst.Services[svc]})
			if rerr == nil {
				var p *proc
				if p, rerr = prepare(inst, s[0]); rerr == nil {
					rerr = p.start(ctx, "")
				}
			}
			err = errors.Join(err, rerr)
		}
		if err != nil {
			return copied, err
		}
		if keeps {
			copied = append(copied, svc)
		}
	}
	return copied, nil
}

func (Driver) DeleteSnapshot(ctx context.Context, name string) error {
	return os.RemoveAll(snapDir(name))
}

func (Driver) Snapshots(ctx context.Context) ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(registry.StateDir(), "snapshots"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, err
}

func (Driver) LogsCommand(inst *registry.Instance, services []string, follow bool) ([]string, error) {
	if len(services) == 0 {
		services = running(inst.Name)
	}
	argv := []string{"tail", "-n", "100"}
	if follow {
		argv = append(argv, "-F")
	}
	for _, svc := range services {
		argv = append(argv, logFile(inst.Name, svc))
	}
	if len(services) == 0 {
		return nil, fmt.Errorf("%s has no native services yet: holt up first", inst.Name)
	}
	return argv, nil
}

// ExecCommand runs cmd on the host with the service's tools on PATH and its
// env, so psql and redis-cli reach the instance's server.
func (Driver) ExecCommand(inst *registry.Instance, service string, cmd []string, tty bool) ([]string, error) {
	s, err := catalog.Resolve(map[string]string{service: inst.Services[service]})
	if err != nil {
		return nil, err
	}
	p, err := prepare(inst, s[0])
	if err != nil {
		return nil, err
	}
	// sh finds cmd on the new PATH; env alone may search the old one.
	argv := append([]string{"env"}, p.env[len(os.Environ()):]...)
	return append(append(argv, "sh", "-c", `exec "$@"`, "sh"), cmd...), nil
}
