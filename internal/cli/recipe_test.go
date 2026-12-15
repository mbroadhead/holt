package cli

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/manifest"
)

// What holt push packs of provides and needs loads back as a holt.yml, and
// leaves out an output only a host process serves.
func TestServiceOutputsLoadBack(t *testing.T) {
	out := serviceOutputs(map[string]manifest.Provide{
		"http":  {Service: "www", Port: 80},
		"admin": {Process: "admin"},
	})
	if len(out) != 1 || out["http"].Port != 80 {
		t.Fatalf("outputs: %v", out)
	}
	data, err := yaml.Marshal(map[string]any{"provides": out, "needs": map[string]manifest.Need{"API_URL": {Kind: "http"}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "holt.yml"), data, 0o644)
	m, err := manifest.Load(dir)
	if err != nil || m.Provides["http"].Service != "www" || m.Needs["API_URL"].Kind != "http" {
		t.Fatalf("load: %v %+v", err, m)
	}
}
