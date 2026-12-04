package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/manifest"
)

func TestInitWritesAStarterThatLoads(t *testing.T) {
	main, _ := setup(t)
	os.Remove(filepath.Join(main, "holt.yml"))
	os.WriteFile(filepath.Join(main, "Gemfile"), []byte("gem \"rails\", \"~> 8.0\"\n"), 0o644)
	os.WriteFile(filepath.Join(main, "docker-compose.yml"), []byte("services: {}\n"), 0o644)
	path, err := Init(main)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, want := range []string{"preset: rails", `postgres: { version: "16" }`, `redis: { version: "7" }`, "# compose_files: [docker-compose.yml]"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("lacks %q:\n%s", want, data)
		}
	}
	m, err := manifest.Load(main)
	if err != nil || m.Preset != "rails" || m.Services["postgres"].Version != "16" {
		t.Fatalf("%+v %v", m, err)
	}
	if _, err := Init(main); err == nil {
		t.Fatal("overwrote holt.yml")
	}

	os.Remove(path)
	os.Remove(filepath.Join(main, "Gemfile"))
	if _, err := Init(main); err != nil {
		t.Fatal(err)
	}
	if m, err := manifest.Load(main); err != nil || m.Preset != "" || len(m.Services) != 0 {
		t.Fatalf("no preset: %+v %v", m, err)
	}
}
