package envexec

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestEnvAddsEachSecretFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "API_KEY"), []byte("k\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "DB_PASSWORD"), []byte("p"), 0o644)
	os.WriteFile(filepath.Join(dir, "not-a-name"), []byte("x"), 0o644)
	got, err := Env(dir, []string{"PATH=/bin", "DB_PASSWORD=old", "API_KEY_FILE=" + filepath.Join(dir, "API_KEY")})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"PATH=/bin", "API_KEY_FILE=" + filepath.Join(dir, "API_KEY"), "API_KEY=k\n", "DB_PASSWORD=p"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, err := Env(filepath.Join(dir, "none"), []string{"A=1"}); err != nil || !slices.Equal(got, []string{"A=1"}) {
		t.Fatalf("no dir: %v %v", got, err)
	}
}
