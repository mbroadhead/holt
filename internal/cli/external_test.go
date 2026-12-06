package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExternal(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "holt-hello"), []byte("#!/bin/sh\necho hi\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "holt-up"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := Root()
	if path, ok := external(root, []string{"hello", "x"}); !ok || path != filepath.Join(bin, "holt-hello") {
		t.Fatalf("holt hello: %q %v", path, ok)
	}
	for _, args := range [][]string{{"up"}, {"help"}, {"--version"}, {"nothere"}, {}, {"wt", "ls"}} {
		if path, ok := external(root, args); ok {
			t.Errorf("%v ran %s", args, path)
		}
	}
}
