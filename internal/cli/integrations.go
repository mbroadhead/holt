package cli

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/egress"
	"github.com/mbroadhead/holt/internal/integrations"
	"github.com/mbroadhead/holt/internal/workspace"
)

func integrationsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "integrations", Short: "Outside services apps call: their environments, and your credentials for them"}
	cmd.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "Every integration, its environments, and which of your credentials are bound",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reg, err := workspace.Integrations()
			if err != nil {
				return err
			}
			if len(reg) == 0 {
				dirs, _ := workspace.IntegrationsDirs()
				fmt.Printf("no integrations in %s\n", strings.Join(dirs, ", "))
				return nil
			}
			b, err := config.LoadBindings()
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			for _, sname := range slices.Sorted(maps.Keys(reg)) {
				s := reg[sname]
				for _, ename := range slices.Sorted(maps.Keys(s.Envs)) {
					e := s.Envs[ename]
					what := e.URL
					switch {
					case e.Class == "production":
						what = "production: never used locally"
					case len(e.Intercept) > 0:
						what = "mock: intercept " + strings.Join(slices.Sorted(maps.Keys(e.Intercept)), ", ")
					}
					var creds []string
					for _, c := range slices.Sorted(maps.Keys(e.Credentials)) {
						state := "unbound"
						if b.Get(sname, ename, c) != "" {
							state = "bound"
						} else if e.Credentials[c].Mint != "" {
							state = "minted"
						}
						creds = append(creds, c+" "+state)
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", sname, ename, what, strings.Join(creds, ", "))
				}
			}
			return tw.Flush()
		},
	})
	var yes, commands bool
	discover := &cobra.Command{
		Use:   "discover [integration...]",
		Short: "Run the integrations' lookups for your own credentials, report where they are (never values), and bind them",
		Long: "Runs only the find entries the integration files name, in order, for each credential of each non-production\n" +
			"environment. A value found is read to check looks_like, then dropped; output shows where it is.\n" +
			"Confirming writes the references to " + config.BindingsPath() + ", never to a repo; each new\n" +
			"binding is a secret source, so the next holt up asks holt approve.",
		RunE: func(cmd *cobra.Command, args []string) error {
			reg, err := workspace.Integrations()
			if err != nil {
				return err
			}
			b, err := config.LoadBindings()
			if err != nil {
				return err
			}
			run := commands
			if cmds := integrations.Commands(reg, args); len(cmds) > 0 && !run {
				// Integration files may be a remote team repo's: their shell runs only once a person says so.
				run = interactive() && confirm(fmt.Sprintf("The integrations' lookups run these commands here:\n  %s\nRun them?", strings.Join(cmds, "\n  ")))
			}
			rs, err := integrations.Discover(cmd.Context(), reg, args, b, run)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			var bind []integrations.Result
			for _, r := range rs {
				var state string
				switch {
				case r.From != "" && r.Refused != "":
					state = fmt.Sprintf("found: %s; refused: %s", r.Where, r.Refused)
				case r.From != "" && r.From == r.Bound:
					state = "bound: " + r.Where
				case r.From != "":
					state = "found: " + r.Where
					bind = append(bind, r)
				case r.Bound != "":
					state = "bound (no lookup found it now)"
				case r.Mint:
					state = "not found; each instance mints its own"
				case r.Skipped:
					state = "not found; command lookups not run (answer yes, or pass --commands)"
				default:
					state = "not found"
					if r.Where != "" {
						state += " (" + r.Where + ")"
					}
					state += "; get one and bind it in " + config.BindingsPath()
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Integration, r.Env, r.Var, state)
			}
			tw.Flush()
			if len(bind) == 0 {
				return nil
			}
			if !yes && (!interactive() || !confirm(fmt.Sprintf("Bind %d credential(s) in %s?", len(bind), config.BindingsPath()))) {
				fmt.Println("nothing bound")
				return nil
			}
			for _, r := range bind {
				b.Set(r.Integration, r.Env, r.Var, r.From)
			}
			if err := b.Save(); err != nil {
				return err
			}
			fmt.Printf("bound %d; the next holt up asks holt approve for each new source\n", len(bind))
			return nil
		},
	}
	discover.Flags().BoolVar(&yes, "yes", false, "bind what was found without asking")
	discover.Flags().BoolVar(&commands, "commands", false, "run the integrations' command lookups without asking")
	cmd.AddCommand(discover)
	return cmd
}

// printIntegrationMatches says, for each host capture saw, which
// integration it belongs to, its environments, and whether your credentials are
// bound; or that none has it. Nothing when there are no integrations.
func printIntegrationMatches(hosts []egress.Host) error {
	reg, err := workspace.Integrations()
	if err != nil || len(reg) == 0 {
		return err
	}
	b, err := config.LoadBindings()
	if err != nil {
		return err
	}
	fmt.Println()
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, h := range hosts {
		if h.Host == egress.Unknown {
			continue
		}
		s := workspace.Match(reg, h.Host)
		if s == nil {
			fmt.Fprintf(tw, "%s\t-> no integration: add one, or allow or refuse it\n", h.Host)
			continue
		}
		var envs, keys []string
		for _, ename := range slices.Sorted(maps.Keys(s.Envs)) {
			e := s.Envs[ename]
			if e.Class == "production" {
				continue
			}
			envs = append(envs, ename)
			for _, c := range slices.Sorted(maps.Keys(e.Credentials)) {
				state := "not bound"
				if b.Get(s.Name, ename, c) != "" {
					state = "bound"
				}
				keys = append(keys, fmt.Sprintf("your %s %s: %s", ename, c, state))
			}
		}
		fmt.Fprintf(tw, "%s\t-> integration %s: %s\t%s\n", h.Host, s.Name, strings.Join(envs, ", "), strings.Join(keys, "; "))
	}
	return tw.Flush()
}
