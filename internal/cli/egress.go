package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/egress"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
)

func egressCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "egress", Short: "What this instance's allow-list proxies let through or refused"}
	var (
		n                   int
		asJSON, refused, al bool
		container           string
	)
	logCmd := &cobra.Command{
		Use:   "log",
		Short: "Requests through the allow-list proxies since the last up, oldest first",
		Long: "One record per request through a container's proxy-<c>, or a host member's published proxy.\n" +
			"Containers under deny or open egress have no proxy, so nothing is recorded for them; a host\n" +
			"member's rules are advisory, so only what it sent through its proxy shows here.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inst, err := orchestrator.Find(target())
			if err != nil {
				return err
			}
			rs, err := egress.Read(registry.InstanceDir(inst.Name), inst.Name, al)
			if err != nil {
				return err
			}
			rs = slices.DeleteFunc(rs, func(r egress.Record) bool {
				return (container != "" && r.Container != container) || (refused && r.Decision != "refused")
			})
			if n > 0 && len(rs) > n {
				rs = rs[len(rs)-n:]
			}
			if asJSON {
				enc := json.NewEncoder(os.Stdout) // JSONL: one record per line
				for _, r := range rs {
					if err := enc.Encode(r); err != nil {
						return err
					}
				}
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "TIME\tCONTAINER\tMETHOD\tHOST\tPORT\tDECISION")
			for _, r := range rs {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\n", r.Time.Local().Format("2006-01-02 15:04:05"),
					r.Container, r.Method, r.Host, r.Port, r.Decision)
			}
			return w.Flush()
		},
	}
	logCmd.Flags().IntVarP(&n, "lines", "n", 20, "how many of the latest records; 0 for all")
	logCmd.Flags().BoolVar(&asJSON, "json", false, "print JSONL, one record per line")
	logCmd.Flags().StringVar(&container, "container", "", "only this container's proxy")
	logCmd.Flags().BoolVar(&refused, "refused", false, "only refused requests")
	logCmd.Flags().BoolVar(&al, "all", false, "include earlier runs, not only since the last up")
	cmd.AddCommand(logCmd)
	return cmd
}

// egressCounts is allowed and refused requests per container since the last up.
func egressCounts(inst *registry.Instance) map[string][2]int {
	rs, _ := egress.Read(registry.InstanceDir(inst.Name), inst.Name, false) // status is a summary, not a gate
	out := map[string][2]int{}
	for _, r := range rs {
		c := out[r.Container]
		switch r.Decision {
		case "allowed":
			c[0]++
		case "refused":
			c[1]++
		}
		out[r.Container] = c
	}
	return out
}
