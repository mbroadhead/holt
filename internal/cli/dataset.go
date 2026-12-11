package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/mbroadhead/holt/internal/dataset"
	"github.com/mbroadhead/holt/internal/orchestrator"
)

func datasetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dataset",
		Short: "Encrypt the files instances start from, such as a database dump, to a key holt keeps",
		Long: "datasets: in a workspace file names files holt up fetches, checks and pipes into a command\n" +
			"once per instance. An encrypted one is written once, to a dataset key kept as a secret: who\n" +
			"can read the secret can read the file, so adding a reader is holt secret rekey, not a new upload.",
	}

	var to string
	keygen := &cobra.Command{
		Use:   "keygen NAME --to <store>",
		Short: "Make a dataset key and put it in an age store as secret NAME",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := orchestrator.Resolve(cwd())
			if err != nil {
				return err
			}
			r := plan.Resolver()
			// A replaced key leaves every file encrypted to the old one unreadable.
			if has, err := r.Has(args[0], to); err != nil {
				return err
			} else if has {
				return fmt.Errorf("%s already holds %s; files are encrypted to it, so it is kept", to, args[0])
			}
			key, recipient, err := dataset.Keygen()
			if err != nil {
				return err
			}
			if err := r.Set(args[0], to, []byte(key)); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "holt: %s set in %s, encrypting to %s; add under secrets.values:\n", args[0], to, recipient)
			fmt.Printf("%s: { from: %s }\n", args[0], to)
			return nil
		},
	}
	keygen.Flags().StringVar(&to, "to", "", "the age backend to put it in (required)")
	keygen.MarkFlagRequired("to")
	cmd.AddCommand(keygen)

	var key, out string
	encrypt := &cobra.Command{
		Use:   "encrypt FILE --key NAME [-o OUT]",
		Short: "Encrypt a file to the dataset key in secret NAME, and print its sha256 for datasets:",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := orchestrator.Resolve(cwd())
			if err != nil {
				return err
			}
			r := plan.Resolver()
			r.For = "dataset encrypt " + args[0]
			k, err := r.Value(cmd.Context(), key)
			if err != nil {
				return err
			}
			if out == "" {
				out = args[0] + ".age"
			}
			sum, err := dataset.Encrypt(args[0], out, k)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "holt: encrypted %s; upload it and name it in datasets:\n", out)
			fmt.Printf("sha256: %s\n", sum)
			return nil
		},
	}
	encrypt.Flags().StringVar(&key, "key", "", "the secret holding the dataset key (required)")
	encrypt.Flags().StringVarP(&out, "output", "o", "", "where to write it (default FILE.age)")
	encrypt.MarkFlagRequired("key")
	cmd.AddCommand(encrypt)
	return cmd
}
