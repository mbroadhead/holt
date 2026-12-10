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
	if len(d.files) != 1 || !slices.Equal(d.files[0], []string{filepath.Join(main, "docker", "compose.yml")}) {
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

// A repo's own stack: a service named web that publishes nothing, and a gateway
// whose port serves the checkout's web.
func TestComposeFilesWebPort(t *testing.T) {
	main, _ := setup(t)
	d := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"web": nil, "gateway": {80, 3306}}}
	o := Orchestrator{Driver: d}
	ctx := context.Background()
	os.WriteFile(filepath.Join(main, "compose.yml"), []byte("services:\n  web: { image: nginx }\n  gateway: { image: alpine }\n"), 0o644)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("compose_files: [compose.yml]\nweb_port: gateway\n"), 0o644)
	inst, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Ports["web"] == 0 || inst.Ports["web"] != inst.Ports["gateway"] {
		t.Fatalf("web does not go to the gateway: %v", inst.Ports)
	}

	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("compose_files: [compose.yml]\nweb_port: nope\n"), 0o644)
	if _, _, err := o.Up(ctx, main); err == nil || !strings.Contains(err.Error(), "web_port nope") {
		t.Fatalf("unknown web_port: %v", err)
	}
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("compose_files: [compose.yml]\nweb_port: gateway\nprocesses:\n  app: { cmd: x }\n"), 0o644)
	if _, err := Resolve(main); err == nil || !strings.Contains(err.Error(), "PORT") {
		t.Fatalf("web_port with processes: %v", err)
	}
	d.published["web"] = []int{80}
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("compose_files: [compose.yml]\n"), 0o644)
	if _, _, err := o.Up(ctx, main); err == nil || !strings.Contains(err.Error(), "service web publishes") {
		t.Fatalf("web publishing a port: %v", err)
	}
}
