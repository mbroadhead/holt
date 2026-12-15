package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// The reference comes from the command tree, so a new command or flag shows
// up without anyone editing the page.
func TestDocsListEveryCommand(t *testing.T) {
	root := Root()
	page, err := renderDocs(root)
	if err != nil {
		t.Fatal(err)
	}
	html := string(page)
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if !sub.IsAvailableCommand() || sub.Name() == "completion" {
				continue
			}
			if !strings.Contains(html, "<h3>"+sub.CommandPath()+"</h3>") {
				t.Errorf("no reference entry for %s", sub.CommandPath())
			}
			walk(sub)
		}
	}
	walk(root)
	for _, want := range []string{"--destroy-after", "--no-open", "--instance", `id="cmd-snapshot-rm"`, `id="walkthrough"`, `id="scenarios"`, `id="sharing"`, "{{ .Members.api.URL }}", `<img src="data:image/svg`} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %s", want)
		}
	}
}

func TestDocsWritesThePage(t *testing.T) {
	state := t.TempDir()
	t.Setenv("HOLT_STATE_DIR", state)
	root := Root()
	root.SetArgs([]string{"docs", "--no-open"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(state, "docs", "index.html"))
	if err != nil || !strings.HasPrefix(string(data), "<!DOCTYPE html>") {
		t.Fatalf("page: %v", err)
	}
}
