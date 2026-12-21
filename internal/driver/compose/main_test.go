package compose

import (
	"os"
	"testing"
)

// Rendering reads the instance's last file: never the user's own state.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "holt-compose-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOLT_STATE_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
