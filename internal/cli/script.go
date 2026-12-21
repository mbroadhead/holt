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
			// "$@" hands the script the arguments after its name, as they were typed.
			argv := append([]string{"sh", "-c", line + ` "$@"`, name}, args[1:]...)
			return syscall.Exec(sh, argv, hooks.Environ(vars)) // with HOLT_BIN, as a hook gets
		},
	}
	cmd.Flags().SetInterspersed(false) // flags after the name are the script's
	return cmd
}
