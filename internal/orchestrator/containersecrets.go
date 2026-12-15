package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/secrets"
)

// Delivery is what one container is entitled to: the secrets of its own
// member's or component's holt.yml and the workspace's, never another
// member's.
type Delivery struct {
	Names []string // sorted
	Env   bool     // secrets_env: also as env vars
}

// SecretsDir is where holt writes the secret files of an instance's
// containers: only while the instance is up.
func SecretsDir(instance string) string {
	return filepath.Join(registry.InstanceDir(instance), "secrets")
}

// deliverTo records that container gets names, unless there are none.
func (p *Plan) deliverTo(container string, names []string, env bool) {
	if len(names) == 0 {
		return
	}
	if p.Deliver == nil {
		p.Deliver = map[string]Delivery{}
	}
	p.Deliver[container] = Delivery{Names: names, Env: env}
}

// errSecretsEnv is secrets_env where holt runs no container to deliver to.
func errSecretsEnv(where string) error {
	return fmt.Errorf("%ssecrets_env: holt delivers secrets only to the containers of a workspace member's compose: app and of a scenario component's compose files, and here there are none; compose_files services get no secrets yet, so drop secrets_env", where)
}

// deliverSecrets resolves each secret some container gets, with the audit
// log naming those containers, and writes one file per secret under
// SecretsDir, which it leaves holding only those. The values never leave
// those files: the driver mounts them by path. vars is the instance's env,
// which mint commands see. The plan must be approved already.
func (p Plan) deliverSecrets(ctx context.Context, inst *registry.Instance, vars []envgen.Var) (map[string]driver.Delivery, error) {
	dir := SecretsDir(inst.Name)
	if len(p.Deliver) == 0 {
		return nil, os.RemoveAll(dir)
	}
	users := map[string][]string{} // secret -> the containers that get it
	for _, c := range slices.Sorted(maps.Keys(p.Deliver)) {
		for _, n := range p.Deliver[c].Names {
			users[n] = append(users[n], c)
		}
	}
	// 0700 keeps other users of this machine out; the files are 0644 so a
	// container's own user, whatever its uid, can read the one mounted in.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	r := p.Resolver()
	r.Vars = pairs(vars)
	files := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(users)) {
		r.For = "container " + strings.Join(users[name], ", ")
		val, err := r.Value(ctx, name)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, name)
		// In place, not renamed over: a running container's mount keeps the
		// file it started with, so a new value reaches it here.
		if err := os.WriteFile(path, val, 0o644); err != nil {
			return nil, err
		}
		if err := os.Chmod(path, 0o644); err != nil {
			return nil, err
		}
		files[name] = path
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if _, ok := users[e.Name()]; !ok {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return nil, err
			}
		}
	}
	out := map[string]driver.Delivery{}
	for c, d := range p.Deliver {
		del := driver.Delivery{Files: map[string]string{}, Env: d.Env}
		for _, n := range d.Names {
			del.Files[n] = files[n]
		}
		out[c] = del
	}
	return out, nil
}

// dropSecretFiles deletes the instance's secret files, once its containers are gone.
func dropSecretFiles(inst *registry.Instance) error {
	if err := os.RemoveAll(SecretsDir(inst.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// secretDefs is who defined each secret of a workspace instance so far. An
// instance resolves each name once, for every member, so two different
// definitions of one name would hand one member's secret to the others.
type secretDefs map[string]secretDef

type secretDef struct {
	by  string
	def secrets.Value
}

// add records layer's definitions, refusing one that differs from an
// earlier layer's. The same definition twice, as two components of one
// repo give, is fine.
// shortcut: backends of one name stay last-wins, as upstream chose for
// two members' team files; a value from one may then be read from the other.
func (d secretDefs) add(layer string, c secrets.Config) error {
	for _, n := range slices.Sorted(maps.Keys(c.Values)) {
		v := c.Values[n]
		if prev, ok := d[n]; ok && prev.def != v {
			return fmt.Errorf("%s and %s both define secret %s, differently; a workspace instance resolves a name once, so every member would get one of them. Define it once, in the workspace file for a secret every member shares, or rename one", prev.by, layer, n)
		}
		d[n] = secretDef{layer, v}
	}
	return nil
}
