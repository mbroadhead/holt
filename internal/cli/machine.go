package cli

import (
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/orchestrator"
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
		Long: "Idle means no holt up, down, exec or run in the instance for that long, and no process\n" +
			"holt exec or holt run started there still running. Shows what it would do; nothing\n" +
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
