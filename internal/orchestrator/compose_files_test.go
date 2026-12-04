package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestComposeFilesGetPorts(t *testing.T) {
	main, _ := setup(t)
	d := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"cache": {6379, 9000}, "worker": nil}}
	o := Orchestrator{Driver: d}
	ctx := context.Background()
	os.MkdirAll(filepath.Join(main, "docker"), 0o755)
	os.WriteFile(filepath.Join(main, "docker", "compose.yml"), []byte("services:\n  cache: { image: redis }\n  worker: { image: busybox }\n"), 0o644)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("compose_files: [docker/compose.yml]\n"), 0o644)
	inst, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.files, []string{filepath.Join(main, "docker", "compose.yml")}) {
		t.Fatalf("files %v", d.files)
	}
	p1, p2 := inst.Ports["cache"], inst.Ports["cache-9000"]
	if p1 == 0 || p2 == 0 || p1 == p2 {
		t.Fatalf("ports %v", inst.Ports)
	}
	again, _, err := o.Up(ctx, main)
	if err != nil || again.Ports["cache"] != p1 || again.Ports["cache-9000"] != p2 {
		t.Fatalf("ports moved on a second up: %v %v", again.Ports, err)
	}

	os.WriteFile(filepath.Join(main, "docker", "compose.yml"), []byte("services:\n  postgres: { image: postgres }\n"), 0o644)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("compose_files: [docker/compose.yml]\nservices:\n  postgres: {}\n"), 0o644)
	if _, err := Resolve(main); err == nil || !strings.Contains(err.Error(), "catalog service") {
		t.Fatalf("clash with a catalog service: %v", err)
	}
}
