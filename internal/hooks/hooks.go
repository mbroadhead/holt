// Package hooks runs lifecycle shell commands in a checkout with its env.
package hooks

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/mbroadhead/holt/internal/envgen"
)

// Run runs each command in order through sh in dir; the first failure stops it.
func Run(name, dir string, cmds []string, vars []envgen.Var) error {
	for _, c := range cmds {
		fmt.Fprintf(os.Stderr, "holt: %s: %s\n", name, c)
		cmd := exec.Command("sh", "-c", c)
		cmd.Dir = dir
		cmd.Env = Environ(vars)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s hook %q failed: %w; fix it and run holt up again", name, c, err)
		}
	}
	return nil
}

// Check runs a shell test in dir with vars and reports whether it exited 0.
func Check(dir, test string, vars []envgen.Var) bool {
	cmd := exec.Command("sh", "-c", test)
	cmd.Dir = dir
	cmd.Env = Environ(vars)
	return cmd.Run() == nil
}

// Environ is the checkout's env plus HOLT_BIN, so a hook calls back this holt,
// not whichever holt PATH finds.
func Environ(vars []envgen.Var) []string {
	env := envgen.Environ(vars)
	if self, err := os.Executable(); err == nil {
		env = append(env, "HOLT_BIN="+self)
	}
	return env
}
