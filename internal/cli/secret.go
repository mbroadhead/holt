package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/secrets"
)

func secretCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Secrets: where each comes from, the local copies holt keeps, and team age files",
		Long: "secrets: in the workspace file or holt.yml names a source for each secret and, optionally,\n" +
			"an age store that keeps a copy. Values reach holt exec, holt start, hooks and bootstrap\n" +
			"steps, never .holt/env.",
	}
	// approved: a command that reads a source or writes to recipients holt.yml
	// names asks a person first, as holt up does; ls only lists.
	resolver := func(approved bool) (*secrets.Resolver, error) {
		plan, err := orchestrator.ResolveFor(target())
		if err != nil {
			return nil, err
		}
		if approved {
			if err := plan.Approve(); err != nil {
				return nil, err
			}
		}
		return plan.ResolverAs(memberFlag)
	}

	cmd.AddCommand(&cobra.Command{
		Use:   "keygen",
		Short: "Create your age key if you have none, and print your public key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pub, where, created, err := secrets.Keygen(config.Dir())
			if err != nil {
				return err
			}
			if created {
				fmt.Fprintf(os.Stderr, "holt: created %s; keep it private and back it up\n", where)
			} else {
				fmt.Fprintf(os.Stderr, "holt: your key is %s\n", where)
			}
			fmt.Println(pub)
			return nil
		},
	})

	var asJSON bool
	ls := &cobra.Command{
		Use:   "ls",
		Short: "Each secret's source, store, version and freshness; never values",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := resolver(false)
			if err != nil {
				return err
			}
			list, err := r.List()
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "SECRET\tFROM\tKEEP\tSTATE\tVERSION\tFETCHED")
			for _, s := range list {
				fetched := ""
				if !s.Fetched.IsZero() {
					fetched = s.Fetched.Format("2006-01-02 15:04")
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, s.From, or(s.Keep, "-"), s.State, or(s.Version, "-"), fetched)
			}
			return w.Flush()
		},
	}
	ls.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(ls)

	cmd.AddCommand(&cobra.Command{
		Use:   "pull [NAME...]",
		Short: "Fetch secrets from their sources into their stores now",
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := orchestrator.ResolveFor(target())
			if err != nil {
				return err
			}
			// Sources run what holt.yml names, so as for holt up a person approves them first.
			if err := plan.Approve(); err != nil {
				return err
			}
			r, err := plan.ResolverAs(memberFlag)
			if err != nil {
				return err
			}
			pulled, err := r.Pull(cmd.Context(), args)
			if len(pulled) > 0 {
				fmt.Printf("pulled %s\n", strings.Join(pulled, ", "))
			} else if err == nil {
				fmt.Println("nothing to pull: no secret keeps a copy")
			}
			return err
		},
	})

	var to string
	set := &cobra.Command{
		Use:   "set NAME --to <store>",
		Short: "Put a value, from a hidden prompt or stdin, into an age store",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolver(true)
			if err != nil {
				return err
			}
			val, err := readSecret(args[0])
			if err != nil {
				return err
			}
			if err := r.Set(args[0], to, val); err != nil {
				return err
			}
			fmt.Printf("%s set in %s\n", args[0], to)
			return nil
		},
	}
	set.Flags().StringVar(&to, "to", "", "the age backend to put it in (required)")
	set.MarkFlagRequired("to")
	cmd.AddCommand(set)

	var from string
	imp := &cobra.Command{
		Use:   "import NAME --from <backend:ref> --to <store>",
		Short: "Copy a value from a source into an age store, with where it came from",
		Long: "Promoting a value into a team file lets teammates use it with only an age key, which\n" +
			"bypasses the source's own access control and audit log: do it deliberately.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolver(true)
			if err != nil {
				return err
			}
			if err := r.Import(cmd.Context(), args[0], from, to); err != nil {
				return err
			}
			fmt.Printf("%s imported from %s into %s\n", args[0], from, to)
			return nil
		},
	}
	imp.Flags().StringVar(&from, "from", "", "backend:ref to read (required)")
	imp.Flags().StringVar(&to, "to", "", "the age backend to put it in (required)")
	imp.MarkFlagRequired("from")
	imp.MarkFlagRequired("to")
	cmd.AddCommand(imp)

	cmd.AddCommand(&cobra.Command{
		Use:   "rekey <store>",
		Short: "Re-encrypt an age store to its current recipients",
		Long: "Run after secrets.recipients changes. A removed recipient keeps what it already read: rotate those secrets too.\n" +
			"In a workspace, <store> is the backend of that name of the member whose checkout this is (--member names another), else the workspace file's.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolver(true)
			if err != nil {
				return err
			}
			path, err := r.Rekey(args[0])
			if err != nil {
				return err
			}
			fmt.Printf("re-encrypted %s\n", path)
			return nil
		},
	})
	var n int
	logCmd := &cobra.Command{
		Use:   "log",
		Short: "Recent secret accesses on this machine: which secret, from where, for what; never values",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := secrets.ReadAudit(registry.StateDir(), n)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(list)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "TIME\tINSTANCE\tSECRET\tSERVED\tFROM\tFOR\tPID")
			for _, e := range list {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\n", e.Time.Local().Format("2006-01-02 15:04:05"),
					or(e.Instance, e.Group), e.Secret, e.Served, or(e.From, "-"), or(e.For, "-"), e.Pid)
			}
			return w.Flush()
		},
	}
	logCmd.Flags().IntVarP(&n, "lines", "n", 20, "how many of the latest entries")
	logCmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(logCmd)
	return cmd
}

// readSecret reads one line from the terminal without echo, or all of stdin.
func readSecret(name string) ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprintf(os.Stderr, "%s: ", name)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			return nil, fmt.Errorf("no value given")
		}
		return b, nil
	}
	b, err := io.ReadAll(bufio.NewReader(os.Stdin))
	if err != nil {
		return nil, err
	}
	b = []byte(strings.TrimRight(string(b), "\r\n"))
	if len(b) == 0 {
		return nil, fmt.Errorf("no value on stdin")
	}
	return b, nil
}
