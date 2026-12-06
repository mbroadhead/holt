package cli

import (
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/orchestrator"
)

// external is the holt-<name> on PATH that runs as holt <name>, when name is
// no built-in command, the way git and cargo find theirs.
func external(root *cobra.Command, args []string) (string, bool) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", false
	}
	if cmd, _, err := root.Find(args); err == nil && cmd != root {
		return "", false
	}
	for _, c := range root.Commands() { // help and completion, which Find may not report
		if c.Name() == args[0] || c.HasAlias(args[0]) {
			return "", false
		}
	}
	path, err := exec.LookPath("holt-" + args[0])
	return path, err == nil
}

// runExternal execs path with the checkout's instance env, when it has one,
// and HOLT_BIN, so it can call holt back.
func runExternal(path string, args []string) error {
	env := os.Environ()
	if _, vars, err := orchestrator.Env(orchestrator.Target{Dir: cwd()}); err == nil {
		env = envgen.Environ(vars)
	}
	if self, err := os.Executable(); err == nil {
		env = append(env, "HOLT_BIN="+self)
	}
	return syscall.Exec(path, append([]string{path}, args[1:]...), env)
}

// Execute runs holt with args: a built-in command, else an external one.
func Execute(args []string) error {
	root := Root()
	if path, ok := external(root, args); ok {
		return runExternal(path, args)
	}
	root.SetArgs(args)
	return root.Execute()
}
