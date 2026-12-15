//go:build e2e

package e2e

import (
	"encoding/json"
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

// approve records grants as a person in a terminal would: nobody is at one here.
func approve(t *testing.T, r *holt, group string, grants ...string) {
	t.Helper()
	dir := filepath.Join(r.state, "approved")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, group+".json"), []byte(`{"grants": ["`+strings.Join(grants, `", "`)+`"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func marker(t *testing.T, container, want string) {
	t.Helper()
	got, err := exec.Command("docker", "exec", container, "cat", "/marker").CombinedOutput()
	if err != nil || strings.TrimSpace(string(got)) != want {
		t.Fatalf("%s holds %q, want %q: %v", container, got, want, err)
	}
}

func server(t *testing.T, project, service, mark string) string {
	t.Helper()
	return repo(t, map[string]string{
		"holt.yml":    "project: " + project + "\npreset: none\nhooks:\n  after_create: [touch hooked]\ncompose_files: [compose.yml]\n",
		"compose.yml": "services:\n  " + service + ":\n    build: .\n    init: true\n    ports: [\"8080:80\"]\n",
		// COPY, not RUN: a build for another architecture then runs nothing,
		// so --platform needs no emulator, which CI's runner does not have.
		"Dockerfile": "FROM alpine\nCOPY marker.txt /marker\nCMD [\"sleep\", \"3000\"]\n",
		"marker.txt": mark + "\n",
	})
}

// holt push puts the recipe in the image; holt run brings the server up from
// the image alone, in a folder that is no checkout, once a person approved
// what it reaches, and runs none of the author's host commands. holt edit
// moves it to a checkout and holt run back.
func TestPushThenRunFromTheImageAlone(t *testing.T) {
	image := localRegistry(t) + "/e2e/recipe:1"
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", image).Run() }) // after the holt below is destroyed
	r := newHolt(t)
	src := server(t, "e2erecipe", "app", "baked")
	if out := r.must(src, "push", image); out != image {
		t.Fatalf("push printed %q, want the image alone", out)
	}
	if out, err := exec.Command("docker", "rmi", "-f", image).CombinedOutput(); err != nil {
		t.Fatalf("removing the local image, so run must pull: %v\n%s", err, out)
	}

	// The author had no network policy, so the container's egress is open:
	// that is for a person to approve, and nobody is at a terminal.
	if _, err := r.run(t.TempDir(), "run", image); err == nil || !strings.Contains(err.Error(), "egress app open") || !strings.Contains(err.Error(), "in a terminal") {
		t.Fatalf("run before approval: %v", err)
	}
	if left := r.docker("container"); len(left) > 0 {
		t.Fatalf("containers started before approval: %v", left)
	}
	approve(t, r, "recipe", "egress app open", "link * *")
	out := r.must(t.TempDir(), "run", image)
	if !strings.Contains(out, "recipe is up: app:") {
		t.Fatalf("run printed %q", out)
	}
	marker(t, "holt-recipe-app-1", "baked")
	dir := filepath.Join(r.state, "run", "recipe", "recipe")
	if _, err := os.Stat(filepath.Join(dir, "hooked")); err == nil {
		t.Fatal("the author's after_create hook ran on this machine")
	}
	// The instance is pinned to the digest it pulled.
	files, _ := filepath.Glob(filepath.Join(dir, "*compose.yml"))
	if len(files) != 1 {
		t.Fatalf("compose files in %s: %v", dir, files)
	}
	if data, _ := os.ReadFile(files[0]); !strings.Contains(string(data), "/e2e/recipe@sha256:") {
		t.Fatalf("the image is not pinned by digest:\n%s", data)
	}
	if out := r.must(t.TempDir(), "pull", image); !strings.Contains(out, "/e2e/recipe@sha256:") {
		t.Fatalf("pull printed %q", out)
	}

	// As docker run: an image already here is not pulled again, and --pull
	// never refuses one that is not.
	r.must(t.TempDir(), "run", "--pull", "never", image)
	if _, err := r.run(t.TempDir(), "run", "--pull", "never", strings.TrimSuffix(image, ":1")+":absent"); err == nil || !strings.Contains(err.Error(), "not on this machine") {
		t.Fatalf("run --pull never of an image not here: %v", err)
	}

	// holt edit: the same instance builds the member from a checkout.
	os.WriteFile(filepath.Join(src, "marker.txt"), []byte("edited\n"), 0o644)
	r.must(t.TempDir(), "edit", "recipe", "recipe", "--path", src)
	marker(t, "holt-recipe-app-1", "edited")
	// A worktree of that checkout gets an instance of its own, on its own
	// ports, built from the worktree: the committed marker, not the edit.
	// One at a time: a policy puts each instance on four Docker networks,
	// and a developer's machine may be near Docker's limit of about thirty.
	r.must(t.TempDir(), "down", "--instance", "recipe")
	wt := worktree(t, src, "feat")
	r.must(wt, "up")
	marker(t, "holt-recipe-feat-app-1", "baked")
	var insts []struct {
		Name  string         `json:"name"`
		Ports map[string]int `json:"ports"`
	}
	if err := json.Unmarshal([]byte(r.must(wt, "ls", "--json")), &insts); err != nil {
		t.Fatal(err)
	}
	ports := map[string]int{}
	for _, i := range insts {
		ports[i.Name] = i.Ports["app"]
	}
	if ports["recipe"] == 0 || ports["recipe-feat"] == 0 || ports["recipe"] == ports["recipe-feat"] {
		t.Fatalf("the instances' app ports: %v", ports)
	}
	r.must(t.TempDir(), "destroy", "--yes", "--instance", "recipe-feat")
	r.must(t.TempDir(), "run", image)
	marker(t, "holt-recipe-app-1", "baked")

	// --name: a second copy of the same image, on ports of its own. One at a
	// time, for Docker's network limit, as above.
	r.must(t.TempDir(), "down", "--instance", "recipe")
	approve(t, r, "copy", "egress app open", "link * *")
	if out := r.must(t.TempDir(), "run", "--name", "copy", image); !strings.Contains(out, "copy is up: app:") {
		t.Fatalf("run --name printed %q", out)
	}
	marker(t, "holt-copy-app-1", "baked")
	if err := json.Unmarshal([]byte(r.must(wt, "ls", "--json")), &insts); err != nil {
		t.Fatal(err)
	}
	for _, i := range insts {
		ports[i.Name] = i.Ports["app"]
	}
	if ports["copy"] == 0 || ports["copy"] == ports["recipe"] {
		t.Fatalf("the copies' app ports: %v", ports)
	}

	// An image nobody pushed with holt has no recipe to run.
	if _, err := r.run(t.TempDir(), "run", "docker.io/library/alpine"); err == nil || !strings.Contains(err.Error(), "carries no recipe") {
		t.Fatalf("run of a plain image: %v", err)
	}
}

// A repo that holds no holt file and no Dockerfile is pushed from its
// workspace's files, as holt up runs it, with the egress its workspace
// allows, and runs from the image alone.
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
		"e2ewsrecipe.yml":         "name: e2ewsrecipe\nmembers:\n  app: { path: " + src + " }\ncompose_files: [e2ewsrecipe/compose.yml]\nnetwork:\n  egress:\n    box: { allow: [example.com] }\n",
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
	if _, err := other.run(t.TempDir(), "run", image); err == nil || !strings.Contains(err.Error(), "egress box allow example.com") {
		t.Fatalf("run before approval: %v", err)
	}
	approve(t, other, "wsrecipe", "egress box allow example.com", "link * *")
	if out := other.must(t.TempDir(), "run", image); !strings.Contains(out, "wsrecipe is up") {
		t.Fatalf("run printed %q", out)
	}
	marker(t, "holt-wsrecipe-box-1", "from the checkout")
}

// A stack's image lists servers: holt run starts each in one instance, where
// they reach each other by service name, and names every server it cannot
// pull before it starts any.
func TestRunAStack(t *testing.T) {
	reg := localRegistry(t)
	one, two, stack := reg+"/e2e/one:1", reg+"/e2e/two:1", reg+"/e2e/pair:1"
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", one, two, stack, reg+"/e2e/broken:1").Run() })
	r := newHolt(t)
	r.must(server(t, "e2eone", "one", "first"), "push", one, "--platform", "linux/amd64,linux/arm64")
	r.must(server(t, "e2etwo", "two", "second"), "push", two)
	r.must(t.TempDir(), "push", stack, "--stack", one+","+two)
	r.must(t.TempDir(), "push", reg+"/e2e/broken:1", "--stack", one+","+reg+"/e2e/gone:1,"+reg+"/e2e/lost:1")
	if out, err := exec.Command("docker", "rmi", "-f", one, two, stack, reg+"/e2e/broken:1").CombinedOutput(); err != nil {
		t.Fatalf("removing the local images: %v\n%s", err, out)
	}
	// --platform pushed one for both architectures, two for this machine's alone.
	for image, want := range map[string]int{one: 2, two: 1} {
		got := 0
		for _, p := range []string{"linux/amd64", "linux/arm64"} {
			if exec.Command("docker", "pull", "--platform", p, image).Run() == nil {
				got++
			}
		}
		if got != want {
			t.Fatalf("%s pulls for %d platforms, want %d", image, got, want)
		}
		exec.Command("docker", "rmi", "-f", image).Run()
	}

	if _, err := r.run(t.TempDir(), "run", reg+"/e2e/broken:1"); err == nil || !strings.Contains(err.Error(), "cannot get 2 of the 3 servers") ||
		!strings.Contains(err.Error(), "/e2e/gone:1") || !strings.Contains(err.Error(), "/e2e/lost:1") {
		t.Fatalf("run of a stack with servers nobody can pull: %v", err)
	}
	approve(t, r, "pair", "egress one open", "egress two open", "link * *")
	if out := r.must(t.TempDir(), "run", stack); !strings.Contains(out, "pair is up") {
		t.Fatalf("run printed %q", out)
	}
	marker(t, "holt-pair-one-1", "first")
	marker(t, "holt-pair-two-1", "second")
	if out, err := exec.Command("docker", "exec", "holt-pair-one-1", "getent", "hosts", "two").CombinedOutput(); err != nil {
		t.Fatalf("one does not find two by its service name: %v\n%s", err, out)
	}
}
