package compose

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

// copier runs the volume copies; any small image with cp works.
const copier = "alpine:3.20"

func volume(inst *registry.Instance, service string) string { return Project(inst) + "_" + service }

// snapVolume is outside the holt-<instance> namespace, so no instance name
// can collide with it; a named setup's is its own, as its projects are.
// Neither a setup nor a snapshot name holds "_", so no two collide.
func snapVolume(name, service string) string {
	if s := registry.Setup(); s != "" {
		return "holtsnap_" + s + "_" + name + "_" + service
	}
	return legacySnapVolume(name, service)
}

// legacySnapVolume is where every setup kept its snapshots before named
// setups had their own: restore still reads one taken then.
func legacySnapVolume(name, service string) string { return "holtsnap-" + name + "_" + service }

// Snapshot stops inst's containers, copies each service volume into a
// snapshot volume, and brings the containers back if they were running.
func (Driver) Snapshot(ctx context.Context, inst *registry.Instance, name string, services []string) (copied []string, err error) {
	sts, err := Driver{}.Status(ctx, inst)
	if err != nil {
		return nil, err
	}
	wasUp := false
	for _, s := range sts {
		wasUp = wasUp || s.State == "running"
	}
	if wasUp {
		if err := run(ctx, inst, "stop"); err != nil {
			return nil, err
		}
		// Back up whether or not the copy worked.
		defer func() {
			if uerr := run(ctx, inst, "up", "-d", "--wait"); uerr != nil {
				err = errors.Join(err, uerr)
			}
		}()
	}
	// shortcut: a copy that fails midway loses the snapshot it replaces;
	// copy to a temporary volume first if that turns up in practice.
	for _, svc := range services {
		from := volume(inst, svc)
		if docker(ctx, "volume", "inspect", from) != nil {
			continue // no data kept
		}
		to := snapVolume(name, svc)
		if err := docker(ctx, "volume", "rm", "-f", to); err != nil {
			return copied, err
		}
		if err := docker(ctx, "volume", "create",
			"--label", "dev.holt.snapshot="+name, "--label", "dev.holt.service="+svc,
			"--label", "dev.holt.state="+registry.StateDir(), to); err != nil {
			return copied, err
		}
		if err := copyVolume(ctx, from, to); err != nil {
			return copied, err
		}
		copied = append(copied, svc)
	}
	return copied, nil
}

func (Driver) DeleteSnapshot(ctx context.Context, name string) error {
	out, err := exec.CommandContext(ctx, "docker", "volume", "ls", "-q",
		"--filter", "label=dev.holt.snapshot="+name, "--filter", "label=dev.holt.state="+registry.StateDir()).Output()
	if err != nil {
		return fmt.Errorf("docker volume ls: %w", dockerErr(err))
	}
	if vols := strings.Fields(string(out)); len(vols) > 0 {
		return docker(ctx, append([]string{"volume", "rm", "-f"}, vols...)...)
	}
	return nil
}

func (Driver) Snapshots(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, "docker", "volume", "ls", "--filter", "label=dev.holt.state="+registry.StateDir(),
		"--filter", "label=dev.holt.snapshot", "--format", `{{.Label "dev.holt.snapshot"}}`).Output()
	if err != nil {
		return nil, fmt.Errorf("docker volume ls: %w", dockerErr(err))
	}
	seen := map[string]bool{}
	var names []string
	for _, n := range strings.Fields(string(out)) {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names, nil
}

// restore creates the instance's containers and volumes without starting
// them, then fills the volumes from the snapshot.
func restore(ctx context.Context, inst *registry.Instance, r *driver.Restore) error {
	if err := run(ctx, inst, "create", "--build"); err != nil {
		return err
	}
	return fillVolumes(ctx, inst, r)
}

// fillVolumes copies the snapshot into the instance's volumes.
func fillVolumes(ctx context.Context, inst *registry.Instance, r *driver.Restore) error {
	for _, svc := range r.Services {
		// Compose made none for a profile that is off: made here, or docker run
		// would, without the labels destroy and prune find it by.
		if err := docker(ctx, "volume", "create",
			"--label", "com.docker.compose.project="+Project(inst), "--label", "com.docker.compose.volume="+svc,
			"--label", "dev.holt.project="+inst.Project, "--label", "dev.holt.instance="+inst.Name,
			"--label", "dev.holt.state="+registry.StateDir(), "--label", "dev.holt.service="+svc, volume(inst, svc)); err != nil {
			return err
		}
		if err := copyVolume(ctx, snapSource(ctx, r.Name, svc), volume(inst, svc)); err != nil {
			return err
		}
	}
	return nil
}

// snapSource is the volume restore reads svc's snapshot name from: the
// setup's own, else a legacy one this setup took. The default setup still
// writes legacy volumes, so one whose state label is another setup's is not
// this setup's snapshot.
func snapSource(ctx context.Context, name, svc string) string {
	from, old := snapVolume(name, svc), legacySnapVolume(name, svc)
	if from == old || exec.CommandContext(ctx, "docker", "volume", "inspect", from).Run() == nil {
		return from
	}
	out, err := exec.CommandContext(ctx, "docker", "volume", "inspect", "--format", `{{index .Labels "dev.holt.state"}}`, old).Output()
	if err == nil && strings.TrimSpace(string(out)) == registry.StateDir() {
		return old
	}
	return from
}

func copyVolume(ctx context.Context, from, to string) error {
	return docker(ctx, "run", "--rm", "--network", "none", "-v", from+":/from:ro", "-v", to+":/to",
		copier, "sh", "-c", "cp -a /from/. /to/")
}

func docker(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		fmt.Fprint(os.Stderr, string(out))
		return fmt.Errorf("docker %s: %w", strings.Join(args[:2], " "), err)
	}
	return nil
}
