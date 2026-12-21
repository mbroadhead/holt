package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/driver/compose"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
)

// startDetached runs this same holt start again without --detach, in a
// session of its own with its output in a log file, records it on the
// instance, and returns once it has stayed up for a moment.
// member is the one it runs in, "" for all of them or outside a workspace.
func startDetached(inst *registry.Instance, member, what string) error {
	if what == "" {
		what = "all"
	}
	for _, p := range inst.Started {
		if orchestrator.Running(p) && p.Command == what && p.Member == member {
			return fmt.Errorf("%s already runs in the background (pid %d, log %s); holt stop ends it", what, p.Pid, p.Log)
		}
	}
	var args []string
	for _, a := range os.Args[1:] {
		// Any spelling: one passed on would detach again, and again.
		if a != "-d" && a != "--detach" && !strings.HasPrefix(a, "-d=") && !strings.HasPrefix(a, "--detach=") {
			args = append(args, a)
		}
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Join(registry.InstanceDir(inst.Name), "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, strings.TrimSuffix("start-"+member, "-")+"-"+what+".log")
	log, err := os.Create(path) // each run starts its log over
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(self, args...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlives this terminal; its pid names its process group
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-exited:
		out, _ := os.ReadFile(path)
		return fmt.Errorf("%s stopped at once:\n%s", what, strings.TrimSpace(string(out)))
	case <-time.After(time.Second):
	}
	err = registry.Update(func(r *registry.Registry) error {
		cur := r.Instances[inst.Name]
		if cur == nil {
			return nil
		}
		cur.Started = append(slices.DeleteFunc(cur.Started, func(p registry.Proc) bool { return !orchestrator.Running(p) }),
			registry.Proc{Pid: pid, Member: member, Command: what, Started: time.Now(), Log: path})
		return nil
	})
	fmt.Printf("%s runs in the background: pid %d\nlog: %s\nholt stop ends it\n", what, pid, path)
	return err
}

func stopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop [process]",
		Short: "Stop what holt start --detach started for this checkout's instance: one process, or all",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			inst, err := orchestrator.Find(target())
			if err != nil {
				return err
			}
			what := ""
			if len(args) == 1 {
				what = args[0]
			}
			stopped, err := orchestrator.StopStarted(inst.Name, what)
			if err != nil {
				return err
			}
			if len(stopped) == 0 {
				return fmt.Errorf("nothing of %s runs in the background", inst.Name)
			}
			for _, p := range stopped {
				fmt.Printf("stopped %s (pid %d)\n", p.Command, p.Pid)
			}
			return nil
		},
	}
}

func useCmd(o orchestrator.Orchestrator) *cobra.Command {
	var reset bool
	use := &cobra.Command{
		Use:   "use [profile...]",
		Short: "Run this checkout's instance with these compose profiles in place of its config's, and bring it up again",
		Long: "Picks the compose profiles of one instance, as docker compose --profile does: services in a\n" +
			"profile run only while it is on, and a template reads {{ if index .Profiles \"name\" }}.\n" +
			"The choice stays until holt use picks others or --default returns to compose_profiles of\n" +
			"the workspace file or holt.yml. With no profile, prints the ones that are on. Data is kept.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if reset && len(args) > 0 {
				return fmt.Errorf("--default returns to the config's profiles; drop %s", strings.Join(args, " "))
			}
			if !reset && len(args) == 0 {
				inst, err := orchestrator.Find(target())
				if err != nil {
					return err
				}
				from, on := "from the config", inst.Profiles
				if inst.Use != nil {
					from, on = "picked by holt use", inst.Use
				}
				fmt.Printf("%s: %s (%s)\n", inst.Name, or(strings.Join(on, " "), "no profiles"), from)
				return nil
			}
			inst, err := orchestrator.Use(target(), args)
			if err != nil {
				return err
			}
			up, _, err := o.UpWith(cmd.Context(), cwd(), orchestrator.UpOptions{Instance: inst.Name})
			if err != nil {
				return err
			}
			fmt.Printf("%s is up with %s: %s\n", up.Name, or(strings.Join(up.Profiles, " "), "no profiles"), portList(up))
			return nil
		},
	}
	use.Flags().BoolVar(&reset, "default", false, "return to the config's compose_profiles")
	return use
}

func configCmd(o orchestrator.Orchestrator) *cobra.Command {
	return &cobra.Command{
		Use:   "config [WORKSPACE]",
		Short: "Print what holt up would run: this checkout's env, then its compose file; nothing starts",
		Long: "Resolves the instance as holt up does, approval included, and prints the env its host\n" +
			"processes get and the compose file its containers run from, without the secrets holt\n" +
			"delivers; what an env_file: or .env sets is printed as docker compose config does. The\n" +
			"instance's ports are allocated and recorded, as holt up would; nothing is started, linked\n" +
			"or run, and holt destroy releases the ports of an instance that never came up.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var doc []byte
			opts := orchestrator.UpOptions{Instance: instanceFlag, Config: &doc}
			if len(args) == 1 {
				opts.Scenario = args[0]
			}
			inst, vars, err := o.UpWith(cmd.Context(), cwd(), opts)
			if err != nil {
				return err
			}
			env, err := envgen.Format(vars, "dotenv")
			if err != nil {
				return err
			}
			fmt.Printf("# %s: env\n%s\n# %s: compose file\n%s", inst.Name, strings.TrimRight(env, "\n"), inst.Name, doc)
			return nil
		},
	}
}

func watchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "watch [service...]",
		Short: "Sync or rebuild this instance's containers as their checkouts change, as docker compose watch does",
		Long: "Runs docker compose watch on the instance, in the foreground: each develop: section of a\n" +
			"compose file (compose_files, or a scenario component's) syncs files into its container or\n" +
			"rebuilds it when the paths it names change. The instance must be up.",
		RunE: func(cmd *cobra.Command, args []string) error {
			inst, err := orchestrator.Find(target())
			if err != nil {
				return err
			}
			return compose.Watch(cmd.Context(), inst, args)
		},
	}
}
