package cli

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/driver/compose"
	"github.com/mbroadhead/holt/internal/egress"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
)

func captureCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "capture",
		Short: "What this instance looked up and connected to while capture was on",
		Long: "Capture (network: { capture: … } in a workspace, network: capture in a scenario, or holt up\n" +
			"--capture for one run) answers every name nothing in the instance claims with a capture\n" +
			"container, which logs the lookup and what connects next, and refuses or forwards it.",
	}
	captured := func(all bool) (*registry.Instance, []egress.Record, error) {
		inst, err := orchestrator.Find(target())
		if err != nil {
			return nil, nil, err
		}
		rs, err := egress.ReadCapture(registry.InstanceDir(inst.Name), inst.Name, all)
		return inst, rs, err
	}
	var asJSON, all bool
	report := &cobra.Command{
		Use:   "report",
		Short: "Each host capture saw: ports, containers, counts, first and last seen, sample requests",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, rs, err := captured(all)
			if err != nil {
				return err
			}
			hosts := egress.Report(rs)
			if asJSON {
				return printJSON(hosts)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "HOST\tPORTS\tCONTAINERS\tLOOKUPS\tCONNECTIONS\tFIRST\tLAST\tSAMPLES")
			for _, h := range hosts {
				ports := make([]string, len(h.Ports))
				for i, p := range h.Ports {
					ports[i] = fmt.Sprint(p)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\n", h.Host, or(strings.Join(ports, ","), "-"), strings.Join(h.Containers, ","),
					h.Lookups, h.Connections, h.First.Local().Format("15:04:05"), h.Last.Local().Format("15:04:05"), or(strings.Join(h.Samples, "; "), "-"))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			return printIntegrationMatches(hosts)
		},
	}
	report.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	report.Flags().BoolVar(&all, "all", false, "include earlier runs, not only since the last up")
	cmd.AddCommand(report)

	var allSuggest bool
	suggest := &cobra.Command{
		Use:   "suggest",
		Short: "A network section drafted from what capture saw, to edit, not to apply blindly",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, rs, err := captured(allSuggest)
			if err != nil {
				return err
			}
			if len(rs) == 0 {
				return fmt.Errorf("capture saw nothing for %s: holt up --capture, then exercise the app", inst.Name)
			}
			fmt.Print(egress.Suggest(egress.Report(rs)))
			if _, err := os.Stat(compose.CaptureFlows(inst.Name)); err == nil {
				fmt.Printf("# Flows capture saw (mitmproxy's format, readable once the containers trusted its CA): %s\n", compose.CaptureFlows(inst.Name))
			}
			return nil
		},
	}
	suggest.Flags().BoolVar(&allSuggest, "all", false, "include earlier runs, not only since the last up")
	cmd.AddCommand(suggest)

	cmd.AddCommand(&cobra.Command{
		Use:   "reset",
		Short: "Delete capture's CA, log and saved flows; the next capture starts afresh",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, err := orchestrator.Find(target())
			if err != nil {
				return err
			}
			log := egress.Path(registry.InstanceDir(inst.Name), egress.Capture)
			for _, p := range []string{log, log + ".1"} {
				if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
			for _, d := range []string{compose.CaptureCADir(inst.Name), compose.CaptureFlows(inst.Name)} {
				if err := os.RemoveAll(d); err != nil {
					return err
				}
			}
			fmt.Printf("reset capture for %s; a running capture container keeps its CA until the next holt up\n", inst.Name)
			return nil
		},
	})
	return cmd
}
