package hooks

import "testing"

func TestHooksGetHoltBin(t *testing.T) {
	if !Check(t.TempDir(), `test -x "$HOLT_BIN"`, nil) {
		t.Fatal("a hook has no HOLT_BIN to call holt back")
	}
	if err := Run("after_up", t.TempDir(), []string{`test -x "$HOLT_BIN"`}, nil); err != nil {
		t.Fatal(err)
	}
}
