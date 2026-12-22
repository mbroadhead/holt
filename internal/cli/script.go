package cli

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/envgen"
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
			// No PORT: that is the web's, which web_port may route to a container.
			vars = slices.DeleteFunc(vars, func(v envgen.Var) bool { return v.Key == "PORT" })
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
			// No PORT, not even one the shell holds from holt exec or holt start.
			env := slices.DeleteFunc(hooks.Environ(vars), func(kv string) bool { return strings.HasPrefix(kv, "PORT=") })
			if strings.HasPrefix(line, "'/") {
				// A ./ file runs in holt's clone of its source, which a __pycache__ beside it would make an edited one.
				env = append(env, "PYTHONDONTWRITEBYTECODE=1")
			}
			return syscall.Exec(sh, argv, env) // with HOLT_BIN, as a hook gets
		},
	}
	cmd.Flags().SetInterspersed(false) // flags after the name are the script's
	return cmd
}

// scriptArgv is sh running a script with args. A plain command, one line of
// words with nothing that ends or groups it, gets them appended; anything
// else (a pipe, a group, ;, a redirect, several lines) gets them only as
// "$@" ($1...), so a script that takes them must say where they go.
func scriptArgv(name, line string, args []string) ([]string, error) {
	line = strings.TrimSpace(line)
	switch {
	case positional.MatchString(line): // it says where they go
	case plain(line):
		line += ` "$@"`
	case len(args) > 0:
		return nil, fmt.Errorf("script %s is not a plain command, so holt does not append its arguments; put \"$@\" where they go, as in bin/query \"$@\" | jq .", name)
	}
	return append([]string{"sh", "-c", line, name}, args...), nil
}

// plain is a line of words with nothing that ends or groups the command; a
// leading single-quoted word (a ./ file's path, or a path with spaces) is
// one word, whatever it holds.
func plain(line string) bool {
	if q, ok := strings.CutPrefix(line, "'"); ok {
		if _, rest, ok := strings.Cut(q, "'"); ok {
			line = rest
		}
	}
	return !strings.ContainsAny(line, "|;&()<>{}#\n")
}

// positional matches a use of the script's arguments: $@, $*, $1..., ${1}.
var positional = regexp.MustCompile(`\$(\{?[@*1-9])`)
