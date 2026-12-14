package orchestrator

import (
	"os"
	"testing"
	"time"

	"github.com/mbroadhead/holt/internal/registry"
)

// A rename from before the instance was made is of another branch that
// shared its name: that branch's config is not the instance's.
func TestOwnPlanNeedsARenameSinceUp(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	os.WriteFile(dir+"/f", []byte("x"), 0o644)
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "a")
	git(t, dir, "branch", "foo")
	git(t, dir, "branch", "-m", "foo", "bar")
	plan := Plan{Instance: "app-bar"}
	plan.ID.Branch = "bar"
	inst := &registry.Instance{Name: "app-foo", Branch: "foo", Root: dir, Created: time.Now().Add(time.Hour)}
	if ownPlan(plan, inst) {
		t.Fatal("a rename older than the instance made bar its config")
	}
	inst.Created = time.Now().Add(-time.Hour)
	if !ownPlan(plan, inst) {
		t.Fatal("a rename since up was not followed")
	}
}
