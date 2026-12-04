// Package cli is the cobra command tree. It parses flags and prints; the
// orchestrator does the work.
package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/doctor"
	"github.com/mbroadhead/holt/internal/driver/compose"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
	"github.com/mbroadhead/holt/internal/router/caddy"
)

func Root() *cobra.Command {
	rt := caddy.Router{Routes: func() ([]router.Route, error) {
		reg, err := registry.Read()
		if err != nil {
			return nil, err
		}
		return router.Routes(reg), nil
	}}
	o := orchestrator.Orchestrator{Driver: compose.Driver{}, Router: rt}
	root := &cobra.Command{
		Use:           "holt",
		Short:         "Isolated dev infrastructure for every checkout",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().StringVar(&instanceFlag, "instance", "", "act on this instance instead of the current checkout's (not for up and run)")

	root.AddCommand(&cobra.Command{
		Use:   "up",
		Short: "Start this checkout's services and write .holt/env",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if instanceFlag != "" {
				return fmt.Errorf("up works on the current checkout; cd into it instead of --instance")
			}
			inst, _, err := o.Up(cmd.Context(), cwd())
			if err != nil {
				return err
			}
			fmt.Printf("%s is up: %s\n", inst.Name, portList(inst))
			if url, err := rt.URL(cmd.Context(), router.Host(inst)); err == nil {
				fmt.Println(url)
			}
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "down",
		Short: "Stop this checkout's services; data is kept",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, err := o.Down(cmd.Context(), target())
			if err != nil {
				return err
			}
			fmt.Printf("%s is down\n", inst.Name)
			return nil
		},
	})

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

	var statusJSON bool
	status := &cobra.Command{
		Use:   "status",
		Short: "This checkout's instance: services, ports, health",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, sts, err := o.Status(cmd.Context(), target())
			if err != nil {
				return err
			}
			if statusJSON {
				return printJSON(map[string]any{"instance": inst, "services": sts})
			}
			fmt.Printf("%s  %s  %s\nweb port %d\n", inst.Name, inst.State, inst.Root, inst.Ports["web"])
			if url, err := rt.URL(cmd.Context(), router.Host(inst)); err == nil && inst.State == "up" {
				fmt.Println(url)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "SERVICE\tVERSION\tPORT\tSTATE\tHEALTH")
			for _, s := range sts {
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", s.Service, inst.Services[s.Service], inst.Ports[s.Service], s.State, s.Health)
			}
			return w.Flush()
		},
	}
	status.Flags().BoolVar(&statusJSON, "json", false, "print JSON")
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
			_, vars, err := orchestrator.Env(target())
			if err != nil {
				return err
			}
			path, err := exec.LookPath(args[0])
			if err != nil {
				return err
			}
			return syscall.Exec(path, args, envgen.Environ(vars))
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "run [process]",
		Short: "Run a preset process (default web) with this checkout's env",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := "web"
			if len(args) == 1 {
				name = args[0]
			}
			if instanceFlag != "" {
				return fmt.Errorf("run works on the current checkout; cd into it instead of --instance")
			}
			line, err := orchestrator.Process(cwd(), name)
			if err != nil {
				return err
			}
			_, vars, err := orchestrator.Env(target())
			if err != nil {
				return err
			}
			sh, _ := exec.LookPath("sh")
			return syscall.Exec(sh, []string{"sh", "-c", "exec " + line}, envgen.Environ(vars))
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "open",
		Short: "Open this checkout's web URL in the browser",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, err := orchestrator.Find(target())
			if err != nil {
				return err
			}
			url, err := rt.URL(cmd.Context(), router.Host(inst))
			if err != nil {
				return err
			}
			opener := "open"
			if _, err := exec.LookPath(opener); err != nil {
				opener = "xdg-open"
			}
			return exec.Command(opener, url).Run()
		},
	})

	var doctorJSON bool
	doc := &cobra.Command{
		Use:   "doctor",
		Short: "Check Docker, Caddy, ports, DNS and the registry, and print fixes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			checks := doctor.Run(cmd.Context(), cwd())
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
			if caddy.Running(cmd.Context()) {
				routes, err := rt.Routes()
				if err != nil {
					return err
				}
				if err := rt.Rebuild(cmd.Context(), routes); err != nil {
					return err
				}
			} else if err := rt.Ensure(cmd.Context()); err != nil {
				return err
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
	fmt.Fprintln(w, "URL\tUPSTREAM")
	for _, h := range hosts {
		url, _ := caddy.Router{}.URL(cmd.Context(), h[0])
		fmt.Fprintf(w, "%s\t%s\n", url, h[1])
	}
	return w.Flush()
}

// instanceFlag is --instance: act on that instance instead of this checkout's.
var instanceFlag string

func target() orchestrator.Target {
	return orchestrator.Target{Dir: cwd(), Instance: instanceFlag}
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

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func confirm(q string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", q)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y")
}
