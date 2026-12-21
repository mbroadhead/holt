package compose

import (
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/envexec"
	"github.com/mbroadhead/holt/internal/registry"
)

// envExecPath is where a secrets_env container finds holt's binary.
const envExecPath = "/run/holt/holt"

// secretKey is the top-level compose secret of one holt secret.
func secretKey(name string) string { return "holt-" + name }

// selfPath is the holt binary a secrets_env container runs; tests replace it.
var selfPath = func() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

// applySecrets mounts each container's secrets and names them in
// <NAME>_FILE; a container in wrap runs holt __env-exec in front of the
// argv given there. Values never enter the doc: only the files' paths.
// A container the doc does not have, as one in a profile left off, is
// skipped.
func applySecrets(doc map[string]any, deliver map[string]driver.Delivery, wrap map[string][]string, bin string) error {
	services, _ := doc["services"].(map[string]any)
	top, _ := doc["secrets"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(deliver)) {
		d := deliver[name]
		svc, ok := services[name].(map[string]any)
		if !ok || len(d.Files) == 0 {
			continue
		}
		if top == nil {
			top = map[string]any{}
			doc["secrets"] = top
		}
		env := envMap(svc["environment"])
		refs, _ := svc["secrets"].([]any)
		for _, s := range slices.Sorted(maps.Keys(d.Files)) {
			if cur, ok := top[secretKey(s)]; !ok {
				top[secretKey(s)] = map[string]any{"file": d.Files[s]}
			} else if m, _ := cur.(map[string]any); m["file"] != d.Files[s] {
				return fmt.Errorf("compose secret %s is the compose files' own; holt uses the holt- prefix for its secrets", secretKey(s))
			}
			target := driver.SecretDir + "/" + s
			refs = append(refs, map[string]any{"source": secretKey(s), "target": target})
			if _, set := env[s+"_FILE"]; !set {
				env[s+"_FILE"] = target
			}
		}
		svc["secrets"], svc["environment"] = refs, env
		argv, ok := wrap[name]
		if !d.Env || !ok {
			continue
		}
		vols, _ := svc["volumes"].([]any)
		svc["volumes"] = append(vols, map[string]any{"type": "bind", "source": bin, "target": envExecPath, "read_only": true})
		svc["entrypoint"] = append([]any{envExecPath, envexec.Command, "--"}, toAny(argv)...)
		delete(svc, "command") // in the entrypoint now; left here it would be appended again
	}
	return nil
}

// envMap is a service's environment as a map, from either compose form.
func envMap(v any) map[string]any {
	out := map[string]any{}
	switch e := v.(type) {
	case map[string]any:
		maps.Copy(out, e)
	case map[string]string:
		for k, x := range e {
			out[k] = x
		}
	case []any:
		for _, kv := range e {
			s, _ := kv.(string)
			k, val, found := strings.Cut(s, "=")
			if found {
				out[k] = val
			} else {
				out[k] = nil
			}
		}
	}
	return out
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func strs(v any) ([]string, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case []string:
		return t, nil
	case []any:
		out := make([]string, len(t))
		for i, x := range t {
			s, ok := x.(string)
			if !ok {
				return nil, fmt.Errorf("%v is not a string", x)
			}
			out[i] = s
		}
		return out, nil
	}
	return nil, fmt.Errorf("%v is not a list", v)
}

// escape keeps docker compose from interpolating $ in what holt read from
// an image, which compose never saw.
func escape(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strings.ReplaceAll(s, "$", "$$")
	}
	return out
}

// imageConfig is what docker image inspect says of an image that matters here.
type imageConfig struct {
	Os           string
	Architecture string
	Config       struct {
		Entrypoint []string
		Cmd        []string
	}
}

// argvOf is what a container runs: its compose entrypoint, else the
// image's; then its compose command, else, unless compose set the
// entrypoint, the image's. That is Docker's own rule.
func argvOf(svc map[string]any, img imageConfig) ([]string, error) {
	ep, err := strs(svc["entrypoint"])
	if err != nil {
		return nil, fmt.Errorf("entrypoint: %w", err)
	}
	cmd, err := strs(svc["command"])
	if err != nil {
		return nil, fmt.Errorf("command: %w", err)
	}
	_, ownEP := svc["entrypoint"]
	ownEP = ownEP && svc["entrypoint"] != nil
	if !ownEP {
		ep = escape(img.Config.Entrypoint)
	}
	if svc["command"] == nil && !ownEP {
		cmd = escape(img.Config.Cmd)
	}
	argv := append(slices.Clone(ep), cmd...)
	if len(argv) == 0 {
		return nil, errors.New("neither its compose file nor its image gives a command to run")
	}
	return argv, nil
}

// EnvExecSupported says whether holt's binary at bin can run inside a
// container: a statically linked Linux build, on a Linux host (goos).
func EnvExecSupported(goos, bin string) error {
	if goos != "linux" {
		return fmt.Errorf("holt runs on %s here, and only a Linux build of holt runs inside a container", goos)
	}
	f, err := elf.Open(bin)
	if err != nil {
		return fmt.Errorf("%s: %w", bin, err)
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return fmt.Errorf("%s is linked dynamically, so it may not run in the container's libc; build holt with CGO_ENABLED=0", bin)
		}
	}
	return nil
}

// imageSupported says whether holt's binary runs in an image of this platform.
func imageSupported(img imageConfig, goarch string) error {
	if img.Os != "linux" || img.Architecture != goarch {
		return fmt.Errorf("its image is %s/%s, and holt is linux/%s", img.Os, img.Architecture, goarch)
	}
	return nil
}

// envWraps is, for each container whose delivery sets Env, the argv holt
// __env-exec runs in it. It needs each image: it builds or pulls them with
// the compose file holt wrote first. A container where holt's binary cannot
// run fails the whole up: an app that reads env only must not start
// without its secrets.
func envWraps(ctx context.Context, inst *registry.Instance, doc map[string]any, deliver map[string]driver.Delivery) (map[string][]string, string, error) {
	services, _ := doc["services"].(map[string]any)
	var want []string
	for _, name := range slices.Sorted(maps.Keys(deliver)) {
		if d := deliver[name]; d.Env && len(d.Files) > 0 && services[name] != nil {
			want = append(want, name)
		}
	}
	if len(want) == 0 {
		return nil, "", nil
	}
	bin, err := selfPath()
	if err == nil {
		err = EnvExecSupported(runtime.GOOS, bin)
	}
	if err != nil {
		return nil, "", refuseEnv(strings.Join(want, ", "), err)
	}
	wrap := map[string][]string{}
	for _, name := range want {
		svc := services[name].(map[string]any)
		img, err := imageOf(ctx, inst, name, svc)
		if err == nil {
			err = imageSupported(img, runtime.GOARCH)
		}
		var argv []string
		if err == nil {
			argv, err = argvOf(svc, img)
		}
		if err != nil {
			return nil, "", refuseEnv(name, err)
		}
		wrap[name] = argv
	}
	return wrap, bin, nil
}

// lastWraps is envWraps as the instance's last file has them, without
// reading or building an image: for containers that keep running.
func lastWraps(old lastDoc) (wrap map[string][]string, bin string) {
	wrap = map[string][]string{}
	for name, svc := range old.Services {
		argv, err := strs(svc["entrypoint"])
		if err != nil || len(argv) < 3 || argv[0] != envExecPath {
			continue
		}
		wrap[name] = argv[3:] // past envExecPath, its command and --
		vols, _ := svc["volumes"].([]any)
		for _, v := range vols {
			if m, _ := v.(map[string]any); m["target"] == envExecPath {
				bin, _ = m["source"].(string)
			}
		}
	}
	return wrap, bin
}

// refuseEnv is why secrets_env cannot hold for containers, and the way out.
func refuseEnv(containers string, err error) error {
	return fmt.Errorf("secrets_env for %s: %w; holt cannot set its secrets as env vars there, so it starts nothing. Drop secrets_env and have the app read the file named in $<NAME>_FILE", containers, err)
}

// imageOf builds or pulls one service's image with the compose file holt
// wrote, and inspects it.
func imageOf(ctx context.Context, inst *registry.Instance, name string, svc map[string]any) (imageConfig, error) {
	image, _ := svc["image"].(string)
	if image == "" {
		image = Project(inst) + "-" + name // what compose names an image it builds
	}
	switch {
	case svc["build"] != nil:
		if err := run(ctx, inst, "build", name); err != nil {
			return imageConfig{}, err
		}
	case exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil:
		if err := run(ctx, inst, "pull", name); err != nil {
			return imageConfig{}, err
		}
	}
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{json .}}", image).Output()
	if err != nil {
		return imageConfig{}, fmt.Errorf("docker image inspect %s: %w", image, dockerErr(err))
	}
	var img imageConfig
	if err := json.Unmarshal(out, &img); err != nil {
		return imageConfig{}, fmt.Errorf("docker image inspect %s: %w", image, err)
	}
	return img, nil
}
