package orchestrator

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/registry"
)

func (o Orchestrator) console() (driver.Console, error) {
	if c, ok := o.Driver.(driver.Console); ok {
		return c, nil
	}
	return nil, fmt.Errorf("the %s driver has no logs or shell", o.Driver.Name())
}

// runsOn is the instance whose containers run service: its shared server's,
// else inst itself.
func runsOn(inst *registry.Instance, service string) (*registry.Instance, error) {
	name := inst.Shared[service]
	if name == "" {
		return inst, nil
	}
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	srv := reg.Servers[name]
	if srv == nil {
		return nil, fmt.Errorf("shared server %s is not in the registry: holt up again", name)
	}
	return srv.Instance(), nil
}

// LogsCommand is the command that prints the target's logs: every container
// of the instance, or the services named, which must run in one place.
func (o Orchestrator) LogsCommand(t Target, services []string, follow bool) ([]string, error) {
	c, err := o.console()
	if err != nil {
		return nil, err
	}
	inst, err := Find(t)
	if err != nil {
		return nil, err
	}
	on := inst
	for i, svc := range services {
		where, err := runsOn(inst, svc)
		if err != nil {
			return nil, err
		}
		if i > 0 && where.Name != on.Name {
			return nil, fmt.Errorf("%s runs on shared server %s; ask for its logs on their own", svc, where.Name)
		}
		on = where
	}
	return c.LogsCommand(on, services, follow)
}

// ShellCommand is the command that runs cmd in service's container: by
// default the catalog's shell for it (psql, redis-cli), else sh.
func (o Orchestrator) ShellCommand(t Target, service string, cmd []string, tty bool) ([]string, error) {
	c, err := o.console()
	if err != nil {
		return nil, err
	}
	inst, err := Find(t)
	if err != nil {
		return nil, err
	}
	if !known(inst, service) {
		return nil, fmt.Errorf("%s has no container %q (have: %s)", inst.Name, service, strings.Join(containers(inst), ", "))
	}
	on, err := runsOn(inst, service)
	if err != nil {
		return nil, err
	}
	if len(cmd) == 0 {
		if cmd, err = defaultShell(c, inst, on, service); err != nil {
			return nil, err
		}
	}
	return c.ExecCommand(on, service, cmd, tty)
}

// runCheck runs a shell check's command; tests replace it.
var runCheck = func(argv []string) bool {
	cmd := exec.Command(argv[0], argv[1:]...)
	return cmd.Run() == nil
}

// defaultShell is the catalog's shell for service, rendered for inst, or its
// fallback when the check fails; sh for anything the catalog does not know.
func defaultShell(c driver.Console, inst, on *registry.Instance, service string) ([]string, error) {
	version, ok := inst.Services[service]
	if !ok {
		return []string{"sh"}, nil
	}
	s, err := catalog.Get(service)
	if err != nil || s.Shell == "" {
		return []string{"sh"}, nil
	}
	v := envgen.ServiceVars(inst, service, version)
	if inst.Drivers[service] == "native" && s.Native.Shell != "" {
		s.Shell = s.Native.Shell
	}
	shell, err := catalog.Render(s.Shell, v)
	if err != nil {
		return nil, err
	}
	if s.ShellCheck != "" && s.ShellFallback != "" {
		check, err := catalog.Render(s.ShellCheck, v)
		if err != nil {
			return nil, err
		}
		argv, err := c.ExecCommand(on, service, []string{"sh", "-c", check}, false)
		if err != nil {
			return nil, err
		}
		if !runCheck(argv) {
			fallback, err := catalog.Render(s.ShellFallback, v)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(os.Stderr, "holt: %s is not ready (its check failed), so running %s\n", shell, fallback)
			shell = fallback
		}
	}
	return strings.Fields(shell), nil
}

// containers names what runs in containers for inst: catalog services,
// compose_files services and compose members.
func containers(inst *registry.Instance) []string {
	var out []string
	for s := range inst.Services {
		out = append(out, s)
	}
	for s := range inst.Compose {
		out = append(out, s)
	}
	for m, mem := range inst.Members {
		if mem.AppPort != 0 {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

func known(inst *registry.Instance, service string) bool {
	return slices.Contains(containers(inst), service)
}
