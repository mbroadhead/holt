package cli

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/mbroadhead/holt/assets"
	"github.com/mbroadhead/holt/internal/registry"
)

// docsPage is the guide; its command reference is filled from the command
// tree at run time, so it always matches this binary.
//
//go:embed docs.html
var docsPage string

type docFlag struct{ Name, Short, Type, Default, Usage string }

type docCmd struct {
	ID, Path, Short, Long, Use string
	Flags                      []docFlag
	Subs                       []string
}

func docsCmd() *cobra.Command {
	var noOpen bool
	cmd := &cobra.Command{
		Use:   "docs",
		Short: "Open holt's documentation in the browser",
		Long: "Writes the guide, with a command reference taken from this binary, to\n" +
			"docs/index.html in holt's state dir and opens it. --no-open only prints the path.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			page, err := renderDocs(cmd.Root())
			if err != nil {
				return err
			}
			path := filepath.Join(registry.StateDir(), "docs", "index.html")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(path, page, 0o644); err != nil {
				return err
			}
			fmt.Println(path)
			if noOpen {
				return nil
			}
			return openBrowser("file://" + path)
		},
	}
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "write the page and print its path, without opening it")
	return cmd
}

func renderDocs(root *cobra.Command) ([]byte, error) {
	// [[ ]]: the guide shows holt's own {{ }} templates as text.
	t, err := template.New("docs").Delims("[[", "]]").Parse(docsPage)
	if err != nil {
		return nil, err
	}
	var cmds []docCmd
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if !sub.IsAvailableCommand() || sub.Name() == "completion" {
				continue
			}
			d := docCmd{
				ID:    "cmd-" + strings.ReplaceAll(strings.TrimPrefix(sub.CommandPath(), root.Name()+" "), " ", "-"),
				Path:  sub.CommandPath(),
				Short: sub.Short,
				Long:  sub.Long,
				Use:   sub.UseLine(),
				Flags: flagsOf(sub.LocalNonPersistentFlags()),
			}
			for _, s := range sub.Commands() {
				if s.IsAvailableCommand() {
					d.Subs = append(d.Subs, s.Name())
				}
			}
			cmds = append(cmds, d)
			walk(sub)
		}
	}
	walk(root)
	var b bytes.Buffer
	// A data URI keeps the page one self-contained file.
	logo := template.URL("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(assets.PupIcon))
	err = t.Execute(&b, map[string]any{"Commands": cmds, "Global": flagsOf(root.PersistentFlags()), "Logo": logo})
	return b.Bytes(), err
}

func flagsOf(fs *pflag.FlagSet) []docFlag {
	var out []docFlag
	fs.VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		d := docFlag{Name: f.Name, Short: f.Shorthand, Type: f.Value.Type(), Usage: f.Usage}
		if f.Value.Type() != "bool" || f.DefValue != "false" {
			d.Default = f.DefValue
		}
		if d.Type == "bool" {
			d.Type = ""
		}
		out = append(out, d)
	})
	return out
}

// openBrowser opens url with the desktop's opener: open on macOS, else xdg-open.
func openBrowser(url string) error {
	opener := "open"
	if _, err := exec.LookPath(opener); err != nil {
		opener = "xdg-open"
	}
	return exec.Command(opener, url).Run()
}
