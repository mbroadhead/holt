package compose

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A named setup restores from a legacy snapshot volume only when its state
// label is the setup's own: the default setup still writes there.
func TestSnapSourceLegacyOnlyWhenOwn(t *testing.T) {
	bin := t.TempDir()
	// Fake docker: volumes in $FAKE_VOLS exist; each has dev.holt.state $FAKE_STATE.
	os.WriteFile(filepath.Join(bin, "docker"), []byte(`#!/bin/sh
for v; do last=$v; done
case " $FAKE_VOLS " in *" $last "*) ;; *) exit 1;; esac
[ "$3" = --format ] && echo "$FAKE_STATE"
exit 0
`), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOLT_SETUP", "work")
	t.Setenv("HOLT_STATE_DIR", "/state/work")
	t.Setenv("FAKE_VOLS", "holtsnap-seed_postgres")
	ctx := context.Background()

	t.Setenv("FAKE_STATE", "/state/work")
	if got := snapSource(ctx, "seed", "postgres"); got != "holtsnap-seed_postgres" {
		t.Errorf("own legacy snapshot: %s", got)
	}
	t.Setenv("FAKE_STATE", "/state/default")
	if got := snapSource(ctx, "seed", "postgres"); got != "holtsnap_work_seed_postgres" {
		t.Errorf("default setup's legacy snapshot used: %s", got)
	}
	t.Setenv("FAKE_VOLS", "holtsnap-seed_postgres holtsnap_work_seed_postgres")
	if got := snapSource(ctx, "seed", "postgres"); got != "holtsnap_work_seed_postgres" {
		t.Errorf("setup's own snapshot not preferred: %s", got)
	}
}
