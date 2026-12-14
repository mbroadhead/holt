// Package envexec is holt __env-exec: the entrypoint holt puts in front of a
// container's own when its component sets secrets_env. It runs inside the
// container, from holt's binary mounted read-only, reads the secret files
// holt delivered into the env, and execs the original entrypoint and command.
package envexec

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/mbroadhead/holt/internal/driver"
)

// Command is the hidden subcommand's name.
const Command = "__env-exec"

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Env is environ with each file of dir whose name is an env var name set
// from its contents; a secret replaces a variable of the same name.
func Env(dir string, environ []string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return environ, nil
	}
	if err != nil {
		return nil, err
	}
	set := map[string]string{}
	for _, e := range entries {
		if !envName.MatchString(e.Name()) || e.IsDir() {
			continue
		}
		val, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		set[e.Name()] = string(val)
	}
	out := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		_, ours := set[k]
		return ours
	})
	for _, k := range slices.Sorted(maps.Keys(set)) {
		out = append(out, k+"="+set[k])
	}
	return out, nil
}

// Main runs args, after an optional --, with the secrets in its env. It
// returns only on failure.
func Main(args []string) error {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return errors.New("no command to run")
	}
	env, err := Env(driver.SecretDir, os.Environ())
	if err != nil {
		return err
	}
	path := args[0]
	if !strings.Contains(path, "/") {
		// The container's PATH: os.Environ is the container's env.
		if path, err = exec.LookPath(args[0]); err != nil {
			return err
		}
	}
	if err := syscall.Exec(path, args, env); err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	return nil
}
