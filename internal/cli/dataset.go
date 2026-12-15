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

	// The plan a key is read from: the named workspace's, else the target's.
	var named string
	cmd.PersistentFlags().StringVar(&named, "workspace", "", "the workspace or scenario, for a repo in several before an instance of it exists")
	resolve := func() (orchestrator.Plan, error) {
		if named != "" {
			return orchestrator.ResolveNamed(cwd(), named)
		}
		return orchestrator.ResolveFor(target())
	}

	var to string
	keygen := &cobra.Command{
		Use:   "keygen NAME --to <store>",
		Short: "Make a dataset key and put it in an age store as secret NAME",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := resolve()
			if err != nil {
				return err
			}
			// The key goes to recipients holt.yml names, so a person approves them first.
			if err := plan.Approve(); err != nil {
				return err
			}
			r, err := plan.ResolverAs(memberFlag)
			if err != nil {
				return err
			}
			// A replaced key leaves every file encrypted to the old one unreadable.
			if has, err := r.Has(args[0], to); err != nil {
				return err
			} else if has {
				return fmt.Errorf("%s already holds %s; files are encrypted to it, so it is kept: holt dataset rotate replaces it", to, args[0])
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
		Long:  "FILE - reads stdin, so a dump piped in is never written in clear; it needs -o.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] == "-" && out == "" {
				return fmt.Errorf("encrypt - reads stdin and has no file to name the output after; pass -o OUT")
			}
			plan, err := resolve()
			if err != nil {
				return err
			}
			// The key's source may run what holt.yml names, so a person approves it first.
			if err := plan.Approve(); err != nil {
				return err
			}
			r, err := plan.ResolverAs(memberFlag)
			if err != nil {
				return err
			}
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

	var dir string
	rotate := &cobra.Command{
		Use:   "rotate NAME [--dir DIR]",
		Short: "Replace the dataset key in secret NAME, and encrypt every dataset that uses it to the new one",
		Long: "After removing a recipient: a new key, encrypted to the store's current recipients, and each\n" +
			"dataset with key: NAME encrypted again into DIR without writing it in clear. Upload the files,\n" +
			"put their url and sha256 in datasets:, and commit that with the store, together. Each instance\n" +
			"loads a rotated file again, since its sha256 is new.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := resolve()
			if err != nil {
				return err
			}
			// It reads the old key from its source and writes the new one to holt.yml's recipients.
			if err := plan.Approve(); err != nil {
				return err
			}
			done, err := plan.RotateKey(cmd.Context(), args[0], dir)
			if err != nil {
				return err
			}
			for _, d := range done {
				fmt.Printf("%s:\n  url: %s\n  sha256: %s\n", d.Dataset, d.URL, d.SHA256)
			}
			fmt.Fprint(os.Stderr, plan.RotateNextSteps(args[0], done))
			return nil
		},
	}
	rotate.Flags().StringVar(&dir, "dir", ".", "where to write the files")
	cmd.AddCommand(rotate)
	return cmd
}
