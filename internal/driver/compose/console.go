package compose

import (
	"fmt"

	"github.com/mbroadhead/holt/internal/registry"
)

func argv(inst *registry.Instance, args ...string) ([]string, error) {
	if !exists(inst) {
		return nil, fmt.Errorf("%s has no containers yet: holt up first", inst.Name)
	}
	return append([]string{"docker", "compose", "-p", Project(inst), "-f", file(inst)}, args...), nil
}

func (Driver) LogsCommand(inst *registry.Instance, services []string, follow bool) ([]string, error) {
	args := []string{"logs"}
	if follow {
		args = append(args, "--follow")
	}
	return argv(inst, append(args, services...)...)
}

// ExecCommand runs cmd in service's running container; without a terminal,
// no tty is asked for, so piped input works.
func (Driver) ExecCommand(inst *registry.Instance, service string, cmd []string, tty bool) ([]string, error) {
	args := []string{"exec"}
	if !tty {
		args = append(args, "-T")
	}
	return argv(inst, append(append(args, service), cmd...)...)
}
