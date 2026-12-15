//go:build e2e

package e2e

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// localRegistry starts a throwaway registry and returns its host:port, which
// docker pushes to and pulls from without a login. It listens on the daemon's
// own loopback (--network host): Docker Desktop's daemon, in its VM, reaches
// no port published to the Mac's.
func localRegistry(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String() // free here, and so most likely in the VM too
	l.Close()
	out, err := exec.Command("docker", "run", "-d", "--rm", "--network", "host", "-e", "REGISTRY_HTTP_ADDR="+addr, "registry:2").Output()
	if err != nil {
		t.Fatalf("starting a registry: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", "-v", id).Run() })
	time.Sleep(2 * time.Second) // docker run -d returns before the registry listens
	return addr
}

// holt push puts the recipe in the image; holt run brings the server up from
// the image alone, in a folder that is no checkout, and runs none of the
// author's host commands.
func TestPushThenRunFromTheImageAlone(t *testing.T) {
	image := localRegistry(t) + "/e2e/recipe:1"
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", image).Run() }) // after the holt below is destroyed
	r := newHolt(t)
	src := repo(t, map[string]string{
		"holt.yml":    "project: e2erecipe\npreset: none\nhooks:\n  after_create: [touch hooked]\ncompose_files: [compose.yml]\n",
		"compose.yml": "services:\n  app:\n    build: .\n    init: true\n    ports: [\"8080:80\"]\n",
		"Dockerfile":  "FROM alpine\nRUN echo baked > /marker\nCMD [\"sleep\", \"3000\"]\n",
	})
	if out := r.must(src, "push", image); out != image {
		t.Fatalf("push printed %q, want the image alone", out)
	}
	if out, err := exec.Command("docker", "rmi", "-f", image).CombinedOutput(); err != nil {
		t.Fatalf("removing the local image, so run must pull: %v\n%s", err, out)
	}

	out := r.must(t.TempDir(), "run", image)
	if !strings.Contains(out, "e2erecipe is up: app:") {
		t.Fatalf("run printed %q", out)
	}
	got, err := exec.Command("docker", "exec", "holt-e2erecipe-app-1", "cat", "/marker").CombinedOutput()
	if err != nil || strings.TrimSpace(string(got)) != "baked" {
		t.Fatalf("the container does not run the pushed image: %v\n%s", err, got)
	}
	dir := filepath.Join(r.state, "recipes", strings.TrimSuffix(image, ":1"))
	if _, err := os.Stat(filepath.Join(dir, "hooked")); err == nil {
		t.Fatal("the author's after_create hook ran on this machine")
	}
	if _, err := os.Stat(filepath.Join(dir, "holt.yml")); err != nil {
		t.Fatalf("the recipe is not at %s: %v", dir, err)
	}

	// As docker run: an image already here is not pulled again, and --pull
	// never refuses one that is not.
	r.must(t.TempDir(), "run", "--pull", "never", image)
	if _, err := r.run(t.TempDir(), "run", "--pull", "never", strings.TrimSuffix(image, ":1")+":absent"); err == nil || !strings.Contains(err.Error(), "not on this machine") {
		t.Fatalf("run --pull never of an image not here: %v", err)
	}

	// An image nobody pushed with holt has no recipe to run.
	if _, err := r.run(t.TempDir(), "run", "docker.io/library/alpine"); err == nil || !strings.Contains(err.Error(), "carries no recipe") {
		t.Fatalf("run of a plain image: %v", err)
	}
}

// A repo that holds no holt file and no Dockerfile is pushed from its
// workspace's files, as holt up runs it, and runs from the image alone.
func TestPushPacksAWorkspacesFiles(t *testing.T) {
	image := localRegistry(t) + "/e2e/wsrecipe:1"
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", image).Run() })
	r := newHolt(t)
	src := repo(t, map[string]string{"marker.txt": "from the checkout\n"})
	ws := filepath.Join(r.config, "workspaces")
	if err := os.MkdirAll(filepath.Join(ws, "e2ewsrecipe"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"e2ewsrecipe.yml":         "name: e2ewsrecipe\nmembers:\n  app: { path: " + src + " }\ncompose_files: [e2ewsrecipe/compose.yml]\n",
		"e2ewsrecipe/Dockerfile":  "FROM alpine\nCOPY marker.txt /marker\nCMD [\"sleep\", \"3000\"]\n",
		"e2ewsrecipe/compose.yml": "services:\n  box:\n    build:\n      context: ${HOLT_CHECKOUT_APP}\n      dockerfile: ${HOLT_WORKSPACE_DIR}/e2ewsrecipe/Dockerfile\n    init: true\n",
	} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r.must(src, "push", image)
	if out, err := exec.Command("docker", "rmi", "-f", image).CombinedOutput(); err != nil {
		t.Fatalf("removing the local image, so run must pull: %v\n%s", err, out)
	}
	// Another machine: no workspace file, no checkout.
	other := newHolt(t)
	if out := other.must(t.TempDir(), "run", image); !strings.Contains(out, "e2ewsrecipe is up") {
		t.Fatalf("run printed %q", out)
	}
	got, err := exec.Command("docker", "exec", "holt-e2ewsrecipe-box-1", "cat", "/marker").CombinedOutput()
	if err != nil || strings.TrimSpace(string(got)) != "from the checkout" {
		t.Fatalf("the container does not run the pushed image: %v\n%s", err, got)
	}
}
