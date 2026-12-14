package registry

import (
	"os"
	"path/filepath"
	"testing"
)

// Instances from a registry without Claimed records count as claimed; new ones do not.
func TestClaimsMigration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOLT_STATE_DIR", dir)
	os.WriteFile(filepath.Join(dir, "registry.json"), []byte(`{"instances":{"old":{"name":"old","state":"adopted"}}}`), 0o644)
	if r, err := Read(); err != nil || !r.Instances["old"].Claimed {
		t.Fatalf("old instance not claimed: %v", err)
	}
	Update(func(r *Registry) error {
		r.Instances["new"] = &Instance{Name: "new", State: "adopted"}
		return nil
	})
	r, _ := Read()
	if !r.Instances["old"].Claimed || r.Instances["new"].Claimed {
		t.Fatalf("old %v new %v", r.Instances["old"].Claimed, r.Instances["new"].Claimed)
	}
}
