package cli

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
)

// machineCmds are top, du and gc: every instance on the machine, narrowed by
// --workspace or --instance.
func machineCmds(o orchestrator.Orchestrator) []*cobra.Command {
	var workspace string
	var asJSON, all, yes bool
	var destroyAfter string
	scope := func() orchestrator.Scope { return orchestrator.Scope{Workspace: workspace, Instance: instanceFlag} }

	top := &cobra.Command{
		Use:   "top",
		Short: "Live memory and CPU per workspace, instance and service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rep, err := o.Top(cmd.Context(), scope())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(rep)
			}
			printReport(rep, "MEM", true)
			fmt.Printf("containers %s of %s engine memory; host processes %s\n",
				human(rep.Total-rep.Host), human(rep.Limit), human(rep.Host))
			return nil
		},
	}
	du := &cobra.Command{
		Use:   "du",
		Short: "Disk per workspace, instance and service: volumes, containers, built images",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rep, err := o.Du(cmd.Context(), scope(), all)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(rep)
			}
			if all {
				rep.Rows = append(rep.Rows, orchestrator.Row{Workspace: "not holt", Bytes: rep.Other})
				rep.Total += rep.Other
			}
			printReport(rep, "DISK", false)
			return nil
		},
	}
	du.Flags().BoolVar(&all, "all", false, "add a line for Docker disk holt does not own")

	gc := &cobra.Command{
		Use:   "gc",
		Short: "Stop instances idle longer than gc.idle (default 12h); data is kept",
		Long: "Idle means no holt up, down, exec or start in the instance for that long, and no process\n" +
			"holt exec or holt start started there still running. Shows what it would do; nothing\n" +
			"happens without --yes. gc.idle is set in " + config.Dir() + "/config.yml.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			idle, err := cfg.Idle()
			if err != nil {
				return err
			}
			var after time.Duration
			if destroyAfter != "" {
				if after, err = config.Duration(destroyAfter); err != nil {
					return fmt.Errorf("--destroy-after: %w", err)
				}
			}
			items, err := o.GC(cmd.Context(), scope(), idle, after, yes)
			if asJSON {
				if jerr := printJSON(items); jerr != nil {
					return jerr
				}
				return err
			}
			if len(items) == 0 && err == nil {
				fmt.Printf("nothing to do: no instance up and idle longer than %s", or(cfg.GC.Idle, "12h"))
				if after > 0 {
					fmt.Printf(", or down longer than %s outside a main checkout", destroyAfter)
				}
				fmt.Println()
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ACTION\tINSTANCE\tIDLE")
			for _, it := range items {
				fmt.Fprintf(w, "%s\t%s\t%s\n", it.Action, it.Instance, since(it.IdleSecs))
			}
			w.Flush()
			if err != nil {
				return err
			}
			if !yes {
				fmt.Println("\ndry run: holt gc --yes does this; destroy deletes the instance's data")
			}
			return nil
		},
	}
	gc.Flags().StringVar(&destroyAfter, "destroy-after", "", "also destroy instances down longer than this (e.g. 14d); never a main checkout's")
	gc.Flags().BoolVarP(&yes, "yes", "y", false, "do it")

	cmds := []*cobra.Command{top, du, gc}
	for _, c := range cmds {
		c.Flags().StringVar(&workspace, "workspace", "", "only this workspace (or project)")
		c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	}
	return cmds
}

func printReport(rep orchestrator.Report, unit string, cpu bool) {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	head := "WORKSPACE\tINSTANCE\tSERVICE\t" + unit
	if cpu {
		head += "\tCPU"
	}
	fmt.Fprintln(w, head+"\tSTATE\tIDLE")
	var lastWS, lastInst string
	for _, r := range rep.Rows {
		ws, inst, state, idle := r.Workspace, r.Instance, r.State, since(r.IdleSecs)
		if ws == lastWS {
			ws = ""
		}
		if r.Instance == lastInst {
			inst, state, idle = "", "", ""
		} else if r.State == "" {
			idle = ""
		}
		lastWS, lastInst = r.Workspace, r.Instance
		line := fmt.Sprintf("%s\t%s\t%s\t%s", ws, inst, r.Service, human(r.Bytes))
		if cpu {
			line += fmt.Sprintf("\t%.1f%%", r.CPU)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", line, state, idle)
	}
	fmt.Fprintf(w, "TOTAL\t\t\t%s\n", human(rep.Total))
	w.Flush()
}

func human(b int64) string {
	switch {
	case b >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(b)/1e9)
	case b >= 1e6:
		return fmt.Sprintf("%.0f MB", float64(b)/1e6)
	case b >= 1e3:
		return fmt.Sprintf("%.0f kB", float64(b)/1e3)
	}
	return fmt.Sprintf("%d B", b)
}

// since prints an idle time; zero, meaning in use, is a dash.
func since(secs int64) string {
	d := time.Duration(secs) * time.Second
	switch {
	case d <= 0:
		return "-"
	case d < time.Minute:
		return "<1 m"
	case d < time.Hour:
		return fmt.Sprintf("%d m", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d d", int(d.Hours()/24))
}

func snapshotCmd(o orchestrator.Orchestrator) *cobra.Command {
	var refresh, asJSON bool
	cmd := &cobra.Command{
		Use:   "snapshot [workspace] [name]",
		Short: "Save the main instance's data; new instances of the workspace start from it",
		Long: "Copies the service data of the workspace's (or project's) main-checkout instance,\n" +
			"stopping its services meanwhile. An instance's first holt up restores from the\n" +
			"snapshot, skips bootstrap steps the snapshot marks done, and runs the rest.\n" +
			"With no argument it is this checkout's workspace or project. A second argument\n" +
			"names the snapshot; only holt up --from <name> restores a named one.",
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, label := "", ""
			if len(args) == 2 {
				label = args[1]
			}
			if len(args) > 0 {
				name = args[0]
			} else {
				inst, err := orchestrator.Find(target())
				if err != nil {
					return err
				}
				name = orchestrator.Group(inst)
			}
			snap, err := o.Snapshot(cmd.Context(), name, label, refresh)
			if err != nil {
				return err
			}
			fmt.Printf("snapshot %s saved from %s: %s\n", snap.Name, snap.From, strings.Join(slices.Concat(slices.Sorted(maps.Keys(snap.Services)), snap.Volumes), ", "))
			return nil
		},
	}
	cmd.Flags().BoolVar(&refresh, "refresh", false, "replace the existing snapshot, e.g. after a new dump")
	ls := &cobra.Command{
		Use:   "ls",
		Short: "Every snapshot, where it came from and when",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := orchestrator.Snapshots()
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "WORKSPACE\tNAME\tFROM\tSERVICES\tCREATED")
			for _, s := range list {
				var svcs []string
				for _, k := range slices.Sorted(maps.Keys(s.Services)) {
					svcs = append(svcs, k+":"+s.Services[k])
				}
				svcs = append(svcs, s.Volumes...)
				group, label := orchestrator.SnapshotGroup(s.Name)
				if label == "" {
					label = "(default)"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", group, label, s.From, strings.Join(svcs, " "), s.Created.Format("2006-01-02 15:04"))
			}
			return w.Flush()
		},
	}
	ls.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(ls, &cobra.Command{
		Use:   "rm <workspace> [name]",
		Short: "Delete a snapshot, the default one without a name; instances made from it keep their data",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			label := ""
			if len(args) == 2 {
				label = args[1]
			}
			if err := o.SnapshotRm(cmd.Context(), args[0], label); err != nil {
				return err
			}
			fmt.Printf("snapshot %s deleted\n", strings.Join(args, " "))
			return nil
		},
	})
	return cmd
}

// printOverview is holt status --all: a row per service, and per member or
// web port with url's URL for it, under its instance and workspace.
func printOverview(out io.Writer, ov orchestrator.Overview, url func(inst *registry.Instance, key string) string) error {
	port := func(p int) string { // 0: a container that publishes nothing
		if p == 0 {
			return ""
		}
		return strconv.Itoa(p)
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "WORKSPACE\tKIND\tINSTANCE\tSTATE\tSERVICE\tPORT\tSTATUS\tHEALTH\tURL")
	for _, g := range ov.Groups {
		head := g.Name + "\t" + g.Kind
		row := func(inst, state, rest string) {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", head, inst, state, rest)
			head = "\t"
		}
		for _, oi := range g.Instances {
			inst := oi.Instance
			name, state := inst.Name, inst.State
			if oi.Idle {
				state = "idle"
			}
			line := func(rest string) {
				row(name, state, rest)
				name, state = "", ""
			}
			for _, k := range orchestrator.HostKeys(inst) {
				line(fmt.Sprintf("%s\t%s\t%s\t\t%s", k, port(inst.Ports[k]), oi.Hosts[k], url(inst, k)))
			}
			for _, s := range oi.Services {
				line(fmt.Sprintf("%s\t%s\t%s\t%s\t", s.Service, port(inst.Ports[s.Service]), s.State, s.Health))
			}
			for _, c := range inst.Off {
				line(fmt.Sprintf("%s\t\toff\t\t", c))
			}
		}
		for _, s := range g.Servers {
			row(s.Name, "shared", fmt.Sprintf("%s\t%d\t\t\t", s.Service, s.Port))
		}
		for _, label := range g.Snapshots {
			if label == "" {
				label = "(default)"
			}
			row(label, "snapshot", "\t\t\t\t")
		}
		if head != "\t" {
			row("-", "", "\t\t\t\t")
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, n := range OverviewNotes(ov) {
		fmt.Fprintf(out, "\n%s", n)
	}
	return nil
}

// OverviewNotes explain the instances that are likely left over: idle ones,
// and project instances whose checkout a workspace instance runs.
func OverviewNotes(ov orchestrator.Overview) []string {
	var notes []string
	for _, g := range ov.Groups {
		for _, oi := range g.Instances {
			inst := oi.Instance
			var why []string
			if oi.Idle {
				var ps []string
				for _, k := range orchestrator.HostKeys(inst) {
					if p := inst.Ports[k]; p != 0 {
						ps = append(ps, strconv.Itoa(p))
					}
				}
				if len(ps) == 0 {
					why = append(why, "is up, but no container runs.")
				} else {
					why = append(why, "is up, but no container runs and nothing listens on port "+strings.Join(ps, ", ")+", so its URL answers 502.")
				}
			}
			if len(oi.RunsIn) > 0 {
				why = append(why, "Its checkout also runs in "+strings.Join(oi.RunsIn, ", ")+".")
			}
			if len(why) == 0 {
				continue
			}
			if !oi.Idle {
				why[0] = "is up. " + why[0]
			}
			fix := "holt destroy --instance " + inst.Name + " removes it and its data; holt down --instance " + inst.Name + " only stops it."
			if !oi.Idle {
				fix = "If it is left over: " + fix
			}
			notes = append(notes, fmt.Sprintf("%s %s\n  %s\n", inst.Name, strings.Join(why, " "), fix))
		}
	}
	return notes
}
