// Package cli is the cobra command tree. It parses flags and prints; the
// orchestrator does the work.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/doctor"
	"github.com/mbroadhead/holt/internal/driver/compose"
	"github.com/mbroadhead/holt/internal/driver/mux"
	"github.com/mbroadhead/holt/internal/driver/native"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/pki"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
	"github.com/mbroadhead/holt/internal/router/caddy"
	"github.com/mbroadhead/holt/internal/workspace"
)

func Root() *cobra.Command {
	rt := caddy.Router{Routes: func() ([]router.Route, error) {
		reg, err := registry.Read()
		if err != nil {
			return nil, err
		}
		return router.Routes(reg), nil
	}}
	o := orchestrator.Orchestrator{Driver: mux.Mux{Compose: compose.Driver{}, Native: native.Driver{}}, Router: rt}
	if router.Off() {
		o.Router = nil
	}
	// hostURL is the URL of inst's route to host: through the router, or with
	// routing off, its port on localhost.
	hostURL := func(ctx context.Context, inst *registry.Instance, host string) (string, error) {
		if !router.Off() {
			return rt.URL(ctx, host)
		}
		if u := router.LocalURL(inst, host); u != "" {
			return u, nil
		}
		return "", fmt.Errorf("%s routes nothing to %s", inst.Name, host)
	}
	webURL := func(ctx context.Context, inst *registry.Instance) (string, error) {
		return hostURL(ctx, inst, router.Host(inst))
	}
	if interactive() {
		orchestrator.Confirm = confirm
	}
	root := &cobra.Command{
		Use:           "holt",
		Short:         "Isolated dev infrastructure for every checkout",
		Version:       version(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(versionCmd())

	root.PersistentFlags().StringVar(&instanceFlag, "instance", "", "act on this instance instead of the current checkout's (not for run, start and script)")
	root.PersistentFlags().StringVar(&memberFlag, "member", "", "env, exec, start, script, secret and dataset: another member of this workspace instance")
	var setup string
	root.PersistentFlags().StringVar(&setup, "setup", "", "use this named setup (as HOLT_SETUP does): its own state, config, Docker names, and no router")
	root.PersistentPreRunE = func(*cobra.Command, []string) error {
		if setup != "" {
			os.Setenv("HOLT_SETUP", setup) // and to what holt starts: hooks, processes, holt itself
		}
		return registry.CheckSetup(registry.Setup())
	}

	var from, label string
	var upStart, upCapture bool
	var upOnly, downOnly []string
	up := &cobra.Command{
		Use:   "up [WORKSPACE]",
		Short: "Start this checkout's services and write .holt/env",
		Long: "Starts the instance of this checkout: in a workspace, the one of its branch (or of --label),\n" +
			"with every member. WORKSPACE names the workspace or scenario when the repo is in several,\n" +
			"over holt.local.yml's workspace:. --instance starts a recorded instance from anywhere.\n" +
			"In a scenario, it starts the start: auto components; --only names the ones to start in\n" +
			"their place. Either way, components already running keep running: holt down --only stops one.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if instanceFlag != "" && label != "" {
				return fmt.Errorf("--instance already names its label; drop --label")
			}
			var scenario string
			if len(args) == 1 {
				if instanceFlag != "" {
					return fmt.Errorf("--instance already names its workspace; drop %s", args[0])
				}
				scenario = args[0]
			}
			inst, _, err := o.UpWith(cmd.Context(), cwd(), orchestrator.UpOptions{From: from, Label: label, Instance: instanceFlag, Scenario: scenario, Capture: upCapture, Only: upOnly})
			if err != nil {
				return err
			}
			fmt.Printf("%s is up: %s\n", inst.Name, portList(inst))
			if len(inst.Off) > 0 {
				fmt.Printf("off: %s (holt up --only %s starts them)\n", strings.Join(inst.Off, ", "), strings.Join(inst.Off, ","))
			}
			if url, err := webURL(cmd.Context(), seenFrom(inst, cwd())); err == nil {
				fmt.Println(url)
			}
			if upStart {
				return runAll(cmd.Context(), inst, "web")
			}
			return nil
		},
	}
	up.Flags().StringVar(&from, "from", "", "a new instance's data from the workspace's snapshot of this name")
	up.Flags().StringVar(&label, "label", "", "a workspace instance of this label (<workspace>-<label>) instead of the branch's")
	up.Flags().BoolVar(&upStart, "start", false, "then start every host member's web process, as holt start --all web")
	up.Flags().BoolVar(&upCapture, "capture", false, "capture this run: log every outbound lookup and connection, refuse them; see holt capture")
	up.Flags().StringSliceVar(&upOnly, "only", nil, "a scenario's components to start, in place of its start: auto ones (a,b)")
	root.AddCommand(up)

	down := &cobra.Command{
		Use:   "down",
		Short: "Stop this checkout's services; data is kept",
		Long:  "Stops every service of the instance. In a scenario, --only stops those components and leaves the rest running.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(downOnly) > 0 {
				inst, err := o.DownOnly(cmd.Context(), target(), downOnly)
				if err != nil {
					return err
				}
				if inst.State != "up" {
					fmt.Printf("%s is down\n", inst.Name)
					return nil
				}
				fmt.Printf("%s: %s off; still up: %s\n", inst.Name, strings.Join(downOnly, ", "), strings.Join(slices.Sorted(maps.Keys(inst.Members)), ", "))
				return nil
			}
			inst, err := o.Down(cmd.Context(), target())
			if err != nil {
				return err
			}
			fmt.Printf("%s is down\n", inst.Name)
			return nil
		},
	}
	down.Flags().StringSliceVar(&downOnly, "only", nil, "a scenario's components to stop, leaving the rest running (a,b)")
	root.AddCommand(down)

	var yes bool
	destroy := &cobra.Command{
		Use:   "destroy",
		Short: "Stop this checkout's services, delete their data, release ports",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, err := orchestrator.Find(target())
			if err != nil {
				return err
			}
			if !yes && !confirm(fmt.Sprintf("Delete all data of %s?", inst.Name)) {
				return fmt.Errorf("not destroyed")
			}
			if _, err := o.Destroy(cmd.Context(), target()); err != nil {
				return err
			}
			fmt.Printf("%s destroyed\n", inst.Name)
			return nil
		},
	}
	destroy.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask first")
	root.AddCommand(destroy)

	var statusJSON, statusAll bool
	status := &cobra.Command{
		Use:   "status",
		Short: "This checkout's instance: services, ports, health; --all: every workspace, scenario and instance",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if statusAll {
				ov, err := o.Overview(cmd.Context())
				if err != nil {
					return err
				}
				if statusJSON {
					return printJSON(ov)
				}
				return printOverview(os.Stdout, ov, func(inst *registry.Instance, key string) string {
					if inst.State != "up" {
						return ""
					}
					host := inst.Hosts[key]
					if key == "web" {
						host = router.Host(inst)
					}
					url, _ := hostURL(cmd.Context(), inst, host)
					return url
				})
			}
			inst, sts, err := o.Status(cmd.Context(), target())
			if err != nil {
				return err
			}
			if statusJSON {
				return printJSON(map[string]any{"instance": inst, "services": sts})
			}
			dir := inst.Root
			if m, ok := inst.Members[inst.Self()]; ok {
				dir = m.Checkout
			}
			fmt.Printf("%s  %s  %s\n%s port %d\n", inst.Name, inst.State, dir, inst.Self(), inst.Ports[inst.Self()])
			if url, err := webURL(cmd.Context(), inst); err == nil && inst.State == "up" {
				fmt.Println(url)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "SERVICE\tVERSION\tPORT\tSTATE\tHEALTH")
			for _, s := range sts {
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", s.Service, inst.Services[s.Service], inst.Ports[s.Service], s.State, s.Health)
			}
			for _, c := range inst.Off {
				fmt.Fprintf(w, "%s\t\t\toff\t\n", c) // a start: manual component left off: holt up --only starts it
			}
			if err := w.Flush(); err != nil {
				return err
			}
			if len(inst.Routes) > 0 && inst.State == "up" {
				fmt.Println("\nROUTES")
				for _, label := range slices.Sorted(maps.Keys(inst.Routes)) {
					url, err := hostURL(cmd.Context(), inst, router.RouteHost(inst, label))
					if err != nil {
						url = err.Error()
					}
					fmt.Printf("  %-12s %s\n", label, url)
				}
			}
			if len(inst.Policy) > 0 {
				names := make([]string, 0, len(inst.Policy))
				for n := range inst.Policy {
					names = append(names, n)
				}
				sort.Strings(names)
				fmt.Println("\nNETWORK POLICY")
				counts := egressCounts(inst)
				for _, n := range names {
					line := fmt.Sprintf("  %-12s %s", n, inst.Policy[n])
					if c, ok := counts[n]; ok {
						line += fmt.Sprintf("  (%d allowed, %d refused since up)", c[0], c[1])
					}
					fmt.Println(line)
				}
				if slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "intercept ") }) {
					if exp, err := pki.Expiry(filepath.Join(compose.InterceptCADir(inst.Name), "ca.crt")); err == nil {
						fmt.Printf("  intercept's CA, the instance's own, is in the containers' trust bundle (not those with ca_bundle: false), valid until %s\n", exp.Local().Format("2006-01-02"))
					}
				}
				if _, ok := inst.Policy["capture"]; ok {
					if exp, err := pki.Expiry(filepath.Join(compose.CaptureCADir(inst.Name), "ca.crt")); err == nil {
						fmt.Printf("  capture's CA is in the containers' trust bundle (not those with ca_bundle: false), valid until %s\n", exp.Local().Format("2006-01-02"))
					}
				}
			}
			return nil
		},
	}
	status.Flags().BoolVar(&statusJSON, "json", false, "print JSON")
	status.Flags().BoolVarP(&statusAll, "all", "a", false, "the whole machine: every workspace and scenario, its instances, their services, shared servers and snapshots")
	root.AddCommand(status)

	var lsJSON bool
	ls := &cobra.Command{
		Use:   "ls",
		Short: "Every instance on this machine",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reg, err := registry.Read()
			if err != nil {
				return err
			}
			names := make([]string, 0, len(reg.Instances))
			for n := range reg.Instances {
				names = append(names, n)
			}
			sort.Strings(names)
			if lsJSON {
				list := make([]*registry.Instance, 0, len(names))
				for _, n := range names {
					list = append(list, reg.Instances[n])
				}
				return printJSON(list)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "INSTANCE\tSTATE\tPORTS\tCHECKOUT")
			for _, n := range names {
				inst := reg.Instances[n]
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", inst.Name, inst.State, portList(inst), inst.Root)
			}
			return w.Flush()
		},
	}
	ls.Flags().BoolVar(&lsJSON, "json", false, "print JSON")
	root.AddCommand(ls)

	var format string
	env := &cobra.Command{
		Use:   "env",
		Short: "Print this checkout's env",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, vars, err := orchestrator.Env(target())
			if err != nil {
				return err
			}
			out, err := envgen.Format(vars, format)
			if err != nil {
				return err
			}
			fmt.Print(out)
			return nil
		},
	}
	env.Flags().StringVar(&format, "format", "sh", "sh, dotenv or json")
	root.AddCommand(env)

	root.AddCommand(&cobra.Command{
		Use:   "exec -- <command> [args...]",
		Short: "Run a command with this checkout's env",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			inst, vars, err := orchestrator.Env(target())
			if err != nil {
				return err
			}
			if err := orchestrator.Attach(inst.Name, or(memberFlag, inst.Self()), os.Getpid(), strings.Join(args, " ")); err != nil {
				return err
			}
			sv, err := orchestrator.SecretEnv(cmd.Context(), orchestrator.Target{Instance: inst.Name, Member: or(memberFlag, inst.Self())}, "exec "+args[0])
			if err != nil {
				return err
			}
			vars = append(vars, sv...)
			if memberFlag != "" {
				dir, err := orchestrator.Dir(target())
				if err != nil {
					return err
				}
				if err := os.Chdir(dir); err != nil {
					return err
				}
			}
			path, err := exec.LookPath(args[0])
			if err != nil {
				return err
			}
			return syscall.Exec(path, args, envgen.Environ(vars))
		},
	})

	var follow bool
	logs := &cobra.Command{
		Use:   "logs [service...]",
		Short: "Print the logs of this checkout's containers, or of the services named",
		RunE: func(cmd *cobra.Command, args []string) error {
			argv, err := o.LogsCommand(target(), args, follow)
			if err != nil {
				return err
			}
			return execv(argv)
		},
	}
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new lines")
	root.AddCommand(logs)

	root.AddCommand(&cobra.Command{
		Use:   "sh <service> [-- command...]",
		Short: "Open a shell in a service's container: psql, redis-cli, else sh; or run a command there",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			argv, err := o.ShellCommand(target(), args[0], args[1:], term.IsTerminal(int(os.Stdin.Fd())))
			if err != nil {
				return err
			}
			return execv(argv)
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "init",
		Short: "Write a starter holt.yml from the detected preset",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := orchestrator.Init(cwd())
			if err != nil {
				return err
			}
			fmt.Printf("wrote %s\n", path)
			return nil
		},
	})

	var runPull, runName string
	run := &cobra.Command{
		Use:   "run <image>",
		Short: "Run a server someone pushed, from its image, as docker run does",
		Long: "Pulls the image with your docker login when this machine lacks it, reads the recipe holt push\n" +
			"put inside, and brings up an instance of it from any folder: its containers and the services it\n" +
			"asks for. A stack's image starts every server it lists, in one instance; a server you cannot pull\n" +
			"is named with the others before anything starts. Nothing of a recipe runs on the host, and its\n" +
			"containers reach each other and the hosts the recipe names, nothing else: the first run asks you\n" +
			"to approve those, and a later one only what is new. The instance keeps the image's digest until a\n" +
			"run moves it: --pull always, or holt pull first. holt down, logs and destroy take it by --instance.\n" +
			"--name runs a second copy beside the first, any tag of it: an instance of its own, with its own\n" +
			"ports, data and pinned images, approved on its own.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			inst, err := runImage(cmd.Context(), o, args[0], runPull, runName)
			if err != nil {
				return err
			}
			fmt.Printf("%s is up: %s\n", inst.Name, portList(inst))
			for _, m := range slices.Sorted(maps.Keys(inst.Hosts)) {
				if url, err := hostURL(cmd.Context(), inst, inst.Hosts[m]); err == nil {
					fmt.Println(url)
				}
			}
			fmt.Printf("stop it with holt down --instance %s\n", inst.Name)
			return nil
		},
	}
	run.Flags().StringVar(&runPull, "pull", "missing", "as docker run --pull: missing, always or never")
	run.Flags().StringVar(&runName, "name", "", "as docker run --name: the instance's name instead of the image's last one, for a second copy of it")
	root.AddCommand(run)

	var startEvery, startDetach bool
	start := &cobra.Command{
		Use:   "start [process]",
		Short: "Start a preset or holt.yml process (default web) with this checkout's env, in the foreground or with --detach",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := "web"
			if len(args) == 1 {
				name = args[0]
			}
			if startDetach {
				inst, err := orchestrator.Find(target())
				if err != nil {
					return err
				}
				if startEvery {
					if len(args) == 0 {
						name = ""
					}
					return startDetached(inst, "", name)
				}
				seen, err := orchestrator.FindAs(target())
				if err != nil {
					return err
				}
				return startDetached(inst, seen.Member, name)
			}
			if startEvery {
				inst, err := orchestrator.Find(target())
				if err != nil {
					return err
				}
				if len(args) == 0 {
					name = "" // every process
				}
				return runAll(cmd.Context(), inst, name)
			}
			if instanceFlag != "" {
				return fmt.Errorf("start works on the current checkout; cd into it instead of --instance")
			}
			t := target() // before any chdir, so it names this checkout's instance
			inst, vars, err := orchestrator.Env(t)
			if err != nil {
				return err
			}
			dir, err := orchestrator.Dir(t)
			if err != nil {
				return err
			}
			if err := os.Chdir(dir); err != nil {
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
			p, err := orchestrator.ProcessOf(inst, member, name)
			if err != nil {
				return err
			}
			var lock *os.File
			if p.Scope == "checkout" {
				// The lock names this pid: holt waits on the process while it holds it.
				if lock, err = checkoutLock(dir, name, inst.Name, os.Getpid()); err != nil {
					return err
				}
			}
			if err := orchestrator.Attach(inst.Name, seen.Self(), os.Getpid(), p.Cmd); err != nil {
				return err
			}
			sv, err := orchestrator.SecretEnv(cmd.Context(), orchestrator.Target{Instance: inst.Name, Member: member}, "start "+name)
			if err != nil {
				return err
			}
			vars = append(vars, sv...)
			sh, _ := exec.LookPath("sh")
			argv, env := []string{"sh", "-c", "exec " + p.Cmd}, envgen.Environ(vars)
			if lock != nil {
				return runHolding(lock, sh, argv, env)
			}
			return syscall.Exec(sh, argv, env)
		},
	}
	start.Flags().BoolVar(&startEvery, "all", false, "start it in every host member of the instance at once, output prefixed; with no process, start every process of every member")
	start.Flags().BoolVarP(&startDetach, "detach", "d", false, "run it in the background, its output in a log file; holt stop ends it")
	root.AddCommand(start, scriptCmd(), stopCmd(), useCmd(o), configCmd(o), watchCmd())
	root.AddCommand(pushCmd())
	root.AddCommand(pullCmd(), editCmd(o), searchCmd())

	root.AddCommand(&cobra.Command{
		Use:   "bind <member>=<checkout>",
		Short: "Run a workspace member from another checkout of its repo, and keep it there",
		Long: "Pins the member to the checkout in this checkout's instance (or --instance's) and brings\n" +
			"the instance up again. holt up never moves a pinned member by itself.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			member, path, ok := strings.Cut(args[0], "=")
			if !ok || member == "" || path == "" {
				return fmt.Errorf("want <member>=<checkout>, as in web=../web-feat-x")
			}
			inst, err := o.Bind(cmd.Context(), orchestrator.Target{Dir: cwd(), Instance: instanceFlag}, member, path)
			if err != nil {
				return err
			}
			fmt.Printf("%s runs %s from %s: %s\n", inst.Name, member, inst.Members[member].Checkout, portList(inst))
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "focus [instance]",
		Short: "Point this checkout's .holt/env at one of the instances that run from it",
		Long:  "Without an argument, lists the instances that run from this checkout; * marks the focused one.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if err := orchestrator.Focus(cwd(), args[0]); err != nil {
					return err
				}
				fmt.Printf(".holt/env shows %s\n", args[0])
				return nil
			}
			list, err := orchestrator.Bound(cwd())
			if err != nil {
				return err
			}
			id, err := gitwt.Identify(cwd())
			if err != nil {
				return err
			}
			focused := envgen.Focused(id.Root)
			for _, inst := range list {
				mark := " "
				if inst.Name == focused {
					mark = "*"
				}
				fmt.Printf("%s %s\n", mark, inst.Name)
			}
			return nil
		},
	})

	var keepOff bool
	keep := &cobra.Command{
		Use:   "keep",
		Short: "Mark this checkout's instance kept: holt gc and holt prune never destroy it",
		Long: "For an instance whose data must outlive idle weeks, such as a restored copy of production.\n" +
			"holt gc still stops it when idle; only holt destroy removes it. --off clears the mark.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, err := orchestrator.Keep(target(), !keepOff)
			if err != nil {
				return err
			}
			if inst.Keep {
				fmt.Printf("%s is kept: gc and prune leave it\n", inst.Name)
			} else {
				fmt.Printf("%s is no longer kept\n", inst.Name)
			}
			return nil
		},
	}
	keep.Flags().BoolVar(&keepOff, "off", false, "clear the mark")
	root.AddCommand(keep)

	var openHTTPS bool
	open := &cobra.Command{
		Use:   "open [route]",
		Short: "Open this checkout's web URL in the browser, or a member's or routes: entry's by name",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			inst, err := orchestrator.FindAs(target())
			if err != nil {
				return err
			}
			host := router.Host(inst)
			if len(args) == 1 {
				if host = openHost(inst, args[0]); host == "" {
					names := slices.Sorted(maps.Keys(inst.Hosts))
					for _, l := range slices.Sorted(maps.Keys(inst.Routes)) {
						names = append(names, l)
					}
					return fmt.Errorf("no route %q (there are: %s)", args[0], or(strings.Join(names, ", "), "none"))
				}
			}
			url, err := hostURL(cmd.Context(), inst, host)
			if err != nil {
				return err
			}
			if openHTTPS {
				if router.Off() {
					return fmt.Errorf("HOLT_ROUTER=off: only the router serves HTTPS")
				}
				if url = caddy.TLSURL(cmd.Context(), host); url == "" {
					return fmt.Errorf("the router serves no HTTPS: holt router status says why")
				}
			}
			return openBrowser(url)
		},
	}
	open.Flags().BoolVar(&openHTTPS, "https", false, "open the https:// URL")
	root.AddCommand(open)
	root.AddCommand(docsCmd())

	var clonePath string
	clone := &cobra.Command{
		Use:   "clone <url>",
		Short: "Clone a repo to config.yml's clones layout, such as ~/src/{host}/{owner}/{repo}",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := clonePath
			if path == "" {
				host, owner, repo, err := gitwt.ParseRemote(args[0])
				if err != nil {
					return fmt.Errorf("%w: pass --path", err)
				}
				cfg, err := config.Load()
				if err != nil {
					return err
				}
				if path, err = cfg.ClonePath(host, owner, repo); err != nil {
					return err
				}
			}
			if _, err := os.Stat(path); err == nil {
				return fmt.Errorf("%s already exists", path)
			}
			if err := gitwt.Clone(args[0], path); err != nil {
				return err
			}
			fmt.Println(path) // alone on stdout, so cd "$(holt clone <url>)" works
			fmt.Fprintf(os.Stderr, "next: cd %s && holt up\n", path)
			return nil
		},
	}
	clone.Flags().StringVar(&clonePath, "path", "", "where to clone it (default: config.yml's clones)")
	root.AddCommand(clone)

	var migratePath string
	var migrateYes bool
	migrate := &cobra.Command{
		Use:   "migrate [dir]",
		Short: "Move a repo's main checkout to config.yml's clones layout, keeping its worktrees and instances",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := cwd()
			if len(args) == 1 {
				dir = args[0]
			}
			to, warnings, err := orchestrator.Migrate(dir, migratePath, func(from, to string) bool {
				return migrateYes || confirm(fmt.Sprintf("Move %s to %s?", from, to))
			})
			if err != nil {
				return err
			}
			for _, w := range warnings {
				fmt.Fprintln(os.Stderr, "warning:", w)
			}
			fmt.Println(to)
			return nil
		},
	}
	migrate.Flags().StringVar(&migratePath, "path", "", "where to move it (default: config.yml's clones for its origin)")
	migrate.Flags().BoolVarP(&migrateYes, "yes", "y", false, "do not ask first")
	root.AddCommand(migrate)

	wt := &cobra.Command{Use: "wt", Short: "Worktrees, each with its own instance"}
	var wtPath, wtBase string
	wtNew := &cobra.Command{
		Use:   "new <branch>",
		Short: "Add a worktree for a branch (new or existing) and bring its instance up",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path, inst, err := o.WorktreeNew(cmd.Context(), cwd(), args[0], wtPath, wtBase)
			if err != nil {
				return err
			}
			fmt.Printf("%s is up in %s: %s\n", inst.Name, path, portList(inst))
			if url, err := webURL(cmd.Context(), seenFrom(inst, path)); err == nil {
				fmt.Println(url)
			}
			return nil
		},
	}
	wtNew.Flags().StringVar(&wtPath, "path", "", "where to check it out (default: config.yml's worktrees, else <project>-<branch> beside the main checkout)")
	wtNew.Flags().StringVar(&wtBase, "base", "", "where a new branch starts (default: this checkout's HEAD)")
	wt.AddCommand(wtNew)

	var wtForce, wtYes bool
	wtRm := &cobra.Command{
		Use:   "rm <branch|path>",
		Short: "Destroy a worktree's instance and data, then remove the worktree (the branch stays)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			w, err := orchestrator.WorktreeFind(cwd(), args[0])
			if err != nil {
				return err
			}
			if !wtYes && !confirm(fmt.Sprintf("Remove worktree %s and delete its instance's data (unless other members' worktrees still use it)?", w.Path)) {
				return fmt.Errorf("not removed")
			}
			kept, err := o.WorktreeRm(cmd.Context(), cwd(), w, wtForce)
			if err != nil {
				return err
			}
			fmt.Printf("removed %s\n", w.Path)
			for _, name := range kept {
				fmt.Printf("%s is kept for its other members; this member runs from its main checkout there now\n", name)
			}
			return nil
		},
	}
	wtRm.Flags().BoolVar(&wtForce, "force", false, "remove even with local changes, which are lost")
	wtRm.Flags().BoolVarP(&wtYes, "yes", "y", false, "do not ask first")
	wt.AddCommand(wtRm)

	var wtJSON bool
	wtLs := &cobra.Command{
		Use:   "ls",
		Short: "This repo's checkouts and their instances",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := gitwt.Worktrees(cwd())
			if err != nil {
				return err
			}
			reg, err := registry.Read()
			if err != nil {
				return err
			}
			type row struct {
				gitwt.Worktree
				Instance string `json:"instance,omitempty"`
				State    string `json:"state,omitempty"`
				URL      string `json:"url,omitempty"`
			}
			var rows []row
			for _, w := range list {
				r := row{Worktree: w}
				// The checkout's focused instance first, then the rest that run from it.
				bound, err := orchestrator.Bound(w.Path)
				if err != nil {
					return err
				}
				focused := envgen.Focused(w.Path)
				slices.SortStableFunc(bound, func(a, b *registry.Instance) int {
					return cmpBool(b.Name == focused, a.Name == focused)
				})
				var names []string
				for _, inst := range bound {
					names = append(names, inst.Name)
				}
				if len(bound) > 0 {
					inst := reg.Instances[bound[0].Name]
					r.Instance, r.State = strings.Join(names, ","), inst.State
					if inst.State == "up" {
						as := *inst
						if m := memberOf(inst, w.Path); m != "" {
							as.Member = m
						}
						r.URL, _ = webURL(cmd.Context(), &as)
					}
				}
				rows = append(rows, r)
			}
			if wtJSON {
				return printJSON(rows)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "BRANCH\tINSTANCE\tSTATE\tURL\tPATH")
			for _, r := range rows {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", or(r.Branch, "(detached)"), or(r.Instance, "-"), or(r.State, "-"), or(r.URL, "-"), r.Path)
			}
			return w.Flush()
		},
	}
	wtLs.Flags().BoolVar(&wtJSON, "json", false, "print JSON")
	wt.AddCommand(wtLs)
	root.AddCommand(wt)

	var pruneYes, pruneJSON bool
	prune := &cobra.Command{
		Use:   "prune",
		Short: "Remove instances whose checkout is gone, and Docker resources and state no instance owns",
		Long:  "Shows what it would remove. Nothing is removed without --yes.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			items, err := o.Prune(cmd.Context(), pruneYes)
			if pruneJSON {
				if jerr := printJSON(items); jerr != nil {
					return jerr
				}
				return err
			}
			if len(items) == 0 {
				fmt.Println("nothing to prune")
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "KIND\tNAME\tREASON")
			for _, it := range items {
				fmt.Fprintf(w, "%s\t%s\t%s\n", it.Kind, it.Name, it.Reason)
			}
			w.Flush()
			if err != nil {
				return err
			}
			if pruneYes {
				fmt.Printf("removed %d\n", len(items))
			} else {
				fmt.Println("\ndry run: holt prune --yes removes these, with their data")
			}
			return nil
		},
	}
	prune.Flags().BoolVarP(&pruneYes, "yes", "y", false, "remove them")
	prune.Flags().BoolVar(&pruneJSON, "json", false, "print JSON")
	root.AddCommand(prune)
	root.AddCommand(machineCmds(o)...)
	root.AddCommand(snapshotCmd(o))
	root.AddCommand(secretCmd())
	root.AddCommand(datasetCmd())
	root.AddCommand(egressCmd())
	root.AddCommand(captureCmd())
	root.AddCommand(integrationsCmd())
	root.AddCommand(&cobra.Command{
		Use:   "approve [WORKSPACE]",
		Short: "Approve what this checkout's config newly grants: container egress, links, secrets",
		Long: "holt refuses a config that widens what it grants until a person approves it here, in a\n" +
			"terminal. Agents and CI have none, so they cannot approve their own widening.\n" +
			"WORKSPACE names the workspace or scenario when the repo is in several, as for holt up.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !interactive() {
				return fmt.Errorf("holt approve needs a person at a terminal")
			}
			pending, err := orchestrator.Approve(cwd(), append(args, "")[0])
			if err != nil {
				return err
			}
			if len(pending) == 0 {
				fmt.Println("nothing to approve")
				return nil
			}
			fmt.Printf("approved %d grant(s)\n", len(pending))
			return nil
		},
	})

	ws := &cobra.Command{Use: "ws", Short: "Workspaces: environments that span several repos"}
	ws.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "Every workspace, its members, and its instances with their URLs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := printSources(); err != nil {
				return err
			}
			all, err := workspace.All()
			if err != nil {
				return err
			}
			if len(all) == 0 {
				fmt.Printf("no workspaces in %s\n", workspace.Dir())
				return nil
			}
			reg, err := registry.Read()
			if err != nil {
				return err
			}
			for i, w := range all {
				if i > 0 {
					fmt.Println()
				}
				fmt.Printf("%s  (%s)\n", w.Name, w.File)
				tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
				names := make([]string, 0, len(w.Members))
				for n := range w.Members {
					names = append(names, n)
				}
				sort.Strings(names)
				for _, n := range names {
					kind := "host"
					if w.Members[n].Compose != nil {
						kind = "compose"
					}
					fmt.Fprintf(tw, "  member\t%s\t%s\t%s\n", n, kind, w.Members[n].Path)
				}
				var insts []string
				for name, inst := range reg.Instances {
					if inst.Workspace == w.Name {
						insts = append(insts, name)
					}
				}
				sort.Strings(insts)
				for _, name := range insts {
					inst := reg.Instances[name]
					fmt.Fprintf(tw, "  instance\t%s\t%s\t%s\n", name, inst.State, inst.Root)
					if inst.State != "up" {
						continue
					}
					for _, n := range names {
						if url, err := hostURL(cmd.Context(), inst, inst.Hosts[n]); err == nil {
							fmt.Fprintf(tw, "  \t  %s\t%s\t127.0.0.1:%d\n", n, url, inst.Ports[n])
						}
					}
				}
				tw.Flush()
			}
			return nil
		},
	})
	ws.AddCommand(&cobra.Command{
		Use:   "check",
		Short: "Check every workspace file: it loads, members are checkouts, templates name real members",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := printSources(); err != nil {
				return err
			}
			files, err := workspace.Files()
			if err != nil {
				return err
			}
			found, err := workspace.Check()
			if err != nil {
				return err
			}
			for _, f := range found {
				fmt.Printf("%s: %s\n", f.File, f.Problem)
			}
			if len(found) > 0 {
				return fmt.Errorf("%d problem(s) in %d workspace file(s)", len(found), len(files))
			}
			fmt.Printf("%d workspace file(s) ok\n", len(files))
			return nil
		},
	})
	ws.AddCommand(&cobra.Command{
		Use:   "pull [git-url]",
		Short: "Fetch remote workspace sources (config.yml's workspace_dirs and scenarios with git:); holt up never does",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			n := 0
			for _, s := range cfg.Sources() {
				if !s.Remote() || len(args) == 1 && args[0] != s.Git && args[0] != s.String() {
					continue
				}
				n++
				from, to, err := s.Pull()
				switch {
				case err != nil:
					return err
				case from == to:
					fmt.Printf("%s: up to date at %.12s\n", s, to)
				case from == "":
					fmt.Printf("%s: fetched %.12s\n", s, to)
				default:
					fmt.Printf("%s: %.12s -> %.12s\n", s, from, to)
				}
			}
			if n == 0 && len(args) == 1 {
				return fmt.Errorf("no remote source %s in %s", args[0], filepath.Join(config.Dir(), "config.yml"))
			}
			if n == 0 {
				fmt.Println("no remote sources: add { git: <url> } to workspace_dirs or scenarios in config.yml")
			}
			return nil
		},
	})
	root.AddCommand(ws)

	var doctorJSON bool
	doc := &cobra.Command{
		Use:   "doctor",
		Short: "Check Docker, Caddy, ports, DNS and the registry, and print fixes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			checks := doctor.Run(cmd.Context(), cwd())
			// Without Docker there is no overview; the docker engine check says why.
			if ov, err := o.Overview(cmd.Context()); err == nil {
				checks = append(checks, doctor.Instances(ov)...)
			}
			failed := 0
			for _, c := range checks {
				if c.Status == doctor.Fail {
					failed++
				}
			}
			if doctorJSON {
				if err := printJSON(checks); err != nil {
					return err
				}
			} else {
				w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
				for _, c := range checks {
					fmt.Fprintf(w, "%s\t%s\t%s\n", c.Status, c.Name, c.Detail)
				}
				w.Flush()
				for _, c := range checks {
					if c.Fix != "" {
						fmt.Printf("\n%s (%s):\n  %s\n", c.Name, c.Status, strings.ReplaceAll(c.Fix, "\n", "\n  "))
					}
				}
			}
			if failed > 0 {
				return fmt.Errorf("%d %s failed", failed, map[bool]string{true: "check", false: "checks"}[failed == 1])
			}
			return nil
		},
	}
	doc.Flags().BoolVar(&doctorJSON, "json", false, "print JSON")
	root.AddCommand(doc)

	rtr := &cobra.Command{Use: "router", Short: "Manage the shared Caddy router"}
	rtr.AddCommand(&cobra.Command{
		Use:   "up",
		Short: "Start the router, or rebuild its routes from the registry",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			running := caddy.Running(cmd.Context())
			// Ensure also adds HTTPS to a router that runs without it.
			if err := rt.Ensure(cmd.Context()); err != nil {
				return err
			}
			if running {
				routes, err := rt.Routes()
				if err != nil {
					return err
				}
				if err := rt.Rebuild(cmd.Context(), routes); err != nil {
					return err
				}
			}
			return printRoutes(cmd)
		},
	})
	rtr.AddCommand(&cobra.Command{
		Use:   "down",
		Short: "Stop the router",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return caddy.Stop(cmd.Context()) },
	})
	rtr.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show the router's routes",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return printRoutes(cmd) },
	})
	rtr.AddCommand(&cobra.Command{
		Use:   "trust",
		Short: "Trust the router's HTTPS certificates: add its root to the system keychain (asks for your password)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := caddy.Trust(cmd.Context()); err != nil {
				return err
			}
			fmt.Printf("trusted; tools that ignore the keychain can use %s (NODE_EXTRA_CA_CERTS, curl --cacert)\n", caddy.RootCert())
			return nil
		},
	})
	root.AddCommand(rtr)

	return root
}

func printRoutes(cmd *cobra.Command) error {
	hosts, err := caddy.Hosts(cmd.Context())
	if err != nil {
		if !caddy.Running(cmd.Context()) {
			return router.ErrDown
		}
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "URL\tHTTPS\tUPSTREAM")
	for _, h := range hosts {
		url, _ := caddy.Router{}.URL(cmd.Context(), h[0])
		fmt.Fprintf(w, "%s\t%s\t%s\n", url, or(caddy.TLSURL(cmd.Context(), h[0]), "-"), h[1])
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if caddy.TLSPort(cmd.Context()) == 0 {
		fmt.Println("\nHTTPS is off: ports 443, 8443 and 9443 are taken; free one, then holt router up")
	}
	return nil
}

// execv replaces holt with argv, so its terminal, signals and exit status are the user's.
func execv(argv []string) error {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, argv, os.Environ())
}

// instanceFlag is --instance: act on that instance instead of this checkout's.
var instanceFlag, memberFlag string

func target() orchestrator.Target {
	return orchestrator.Target{Dir: cwd(), Instance: instanceFlag, Member: memberFlag}
}

func cwd() string {
	d, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "holt:", err)
		os.Exit(1)
	}
	return d
}

func portList(inst *registry.Instance) string {
	keys := make([]string, 0, len(inst.Ports))
	for k := range inst.Ports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s:%d", k, inst.Ports[k])
	}
	return strings.Join(parts, " ")
}

// cmpBool orders true before false when called as cmpBool(b, a).
func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// seenFrom is inst as the member that runs from dir's checkout sees it,
// for its own host and port; inst itself when dir runs none.
func seenFrom(inst *registry.Instance, dir string) *registry.Instance {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return inst
	}
	if m := memberOf(inst, id.Root); m != "" {
		as := *inst
		as.Member = m
		return &as
	}
	return inst
}

// memberOf is the member of a workspace instance that runs from checkout.
func memberOf(inst *registry.Instance, checkout string) string {
	for name, m := range inst.Members {
		if m.Checkout == checkout {
			return name
		}
	}
	return ""
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// interactive is true only with a person's terminal on stdin and stderr,
// which an agent's shell and CI lack.
func interactive() bool {
	return os.Getenv("CI") == "" && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
}

func confirm(q string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", q)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y")
}

// printSources lists config.yml's remote workspace sources: URL, ref, the
// commit holt reads and when it was fetched.
func printSources() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	n := 0
	for _, s := range cfg.Sources() {
		if !s.Remote() {
			continue
		}
		n++
		ref := s.Ref
		if ref == "" {
			ref = "(remote HEAD)"
		}
		if commit, at, err := s.Fetched(); errors.Is(err, config.ErrNotFetched) {
			fmt.Fprintf(tw, "source\t%s\t%s\tnever fetched: holt ws pull\n", s.Git, ref)
		} else if err != nil {
			fmt.Fprintf(tw, "source\t%s\t%s\t%v\n", s.Git, ref, err)
		} else {
			fmt.Fprintf(tw, "source\t%s\t%s\t%.12s\tfetched %s\n", s.Git, ref, commit, at.Local().Format("2006-01-02 15:04"))
		}
	}
	tw.Flush()
	if n > 0 {
		fmt.Println()
	}
	return nil
}

// openHost is the hostname holt open <name> opens: a workspace member's, else
// a routes: entry's; "" for neither.
func openHost(inst *registry.Instance, name string) string {
	if h := inst.Hosts[name]; h != "" {
		return h
	}
	if _, ok := inst.Routes[name]; ok {
		return router.RouteHost(inst, name)
	}
	return ""
}
