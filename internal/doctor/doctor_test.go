package doctor

import (
	"path/filepath"
	"testing"

	"github.com/mbroadhead/holt/internal/registry"
)

func TestGoneListsInstancesWhoseCheckoutIsMissing(t *testing.T) {
	here := t.TempDir()
	reg := &registry.Registry{Instances: map[string]*registry.Instance{
		"b-gone": {Name: "b-gone", Root: filepath.Join(here, "deleted")},
		"a-here": {Name: "a-here", Root: here},
		"a-gone": {Name: "a-gone", Root: filepath.Join(here, "also-deleted")},
	}}
	gone := Gone(reg)
	if len(gone) != 2 || gone[0].Name != "a-gone" || gone[1].Name != "b-gone" {
		t.Fatalf("got %v", gone)
	}
}
