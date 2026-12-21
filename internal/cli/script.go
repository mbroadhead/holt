package cli

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/hooks"
	"github.com/mbroadhead/holt/internal/orchestrator"
)

// scriptCmd runs a named script of holt.yml or the workspace member, with
// the arguments after its name: a one-shot command, so no PORT and no lock.
func scriptCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "script [name] [args...]",
		Short: "Run a holt.yml or workspace script in this checkout with its env and arguments; no name lists them",
		RunE: func(cmd *cobra.Command, args []string) error {
			if instanceFlag != "" {
				return fmt.Errorf("script works on the current checkout; cd into it instead of --instance")
			}
			t := target() // before any chdir, so it names this checkout's instance
			inst, vars, err := orchestrator.Env(t)
			if err != nil {
				return err
			}
			seen, err := orchestrator.FindAs(t) // the instance as this checkout's member sees it
			if err != nil {
				return err
			}
			member := seen.Self()
			if inst.Workspace == "" {
				member = ""
			}
			scripts, err := orchestrator.Scripts(inst, member)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				for _, n := range slices.Sorted(maps.Keys(scripts)) {
					fmt.Printf("%s\t%s\n", n, scripts[n])
				}
				return nil
			}
			name := args[0]
			line, ok := scripts[name]
			if !ok {
				return fmt.Errorf("no script %q (there are: %s)", name, or(strings.Join(slices.Sorted(maps.Keys(scripts)), ", "), "none"))
			}
			dir, err := orchestrator.Dir(t)
			if err != nil {
				return err
			}
			if err := os.Chdir(dir); err != nil {
				return err
			}
			if err := orchestrator.Attach(inst.Name, seen.Self(), os.Getpid(), line); err != nil {
				return err
			}
			sv, err := orchestrator.SecretEnv(cmd.Context(), orchestrator.Target{Instance: inst.Name, Member: member}, "script "+name)
			if err != nil {
				return err
			}
			vars = append(vars, sv...)
			sh, err := exec.LookPath("sh")
			if err != nil {
				return err
			}
			argv, err := scriptArgv(name, line, args[1:])
			if err != nil {
				return err
			}
			return syscall.Exec(sh, argv, hooks.Environ(vars)) // with HOLT_BIN, as a hook gets
		},
	}
	cmd.Flags().SetInterspersed(false) // flags after the name are the script's
	return cmd
}

// scriptArgv is sh running a script with args: appended to a one-line
// command, as "$@" ($1...) of a multi-line one.
func scriptArgv(name, line string, args []string) ([]string, error) {
	line = strings.TrimSpace(line)
	if !strings.Contains(line, "\n") {
		// What would cut the appended arguments off the command.
		switch {
		case strings.Contains(line, " #") || strings.Contains(line, "\t#"):
			return nil, fmt.Errorf("script %s: a # comment would swallow its arguments; move it out of the command, or write the script over several lines and use \"$@\"", name)
		case strings.HasSuffix(line, "&") || strings.HasSuffix(line, ";"):
			return nil, fmt.Errorf("script %s ends in %s, which would split its arguments off the command; drop it", name, line[len(line)-1:])
		}
		line += ` "$@"`
	}
	return append([]string{"sh", "-c", line, name}, args...), nil
}
