//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Profiles that leave no container stop the ones that ran, and a snapshot's
// volume of a profile that is off is there once it is on, and goes with destroy.
func TestProfilesOffAndTheirVolumes(t *testing.T) {
	r := newHolt(t)
	main := repo(t, map[string]string{
		"holt.yml": "project: e2eprof\npreset: none\ncompose_files: [compose.yml]\ncompose_profiles: [real]\n",
		"compose.yml": "services:\n  box:\n    image: alpine\n    init: true\n    command: sleep 3000\n    profiles: [real]\n    volumes: [data:/d]\n" +
			"volumes:\n  data: {}\n",
	})
	r.must(main, "up")
	if out, err := exec.Command("docker", "exec", "holt-e2eprof-box-1", "sh", "-c", "echo main > /d/marker").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(r.state, "approved", "e2eprof.json"), []byte(`{"grants": ["egress * open", "snapshot volume data"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.must(main, "snapshot")
	r.must(main, "use", "none")
	if exec.Command("docker", "inspect", "holt-e2eprof-box-1").Run() == nil {
		t.Fatal("box still there with its profile off")
	}

	wt := worktree(t, main, "feat")
	if err := os.WriteFile(filepath.Join(wt, "holt.yml"), []byte("project: e2eprof\npreset: none\ncompose_files: [compose.yml]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.must(wt, "up")
	r.must(wt, "use", "real")
	if out, err := exec.Command("docker", "exec", "holt-e2eprof-feat-box-1", "cat", "/d/marker").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "main" {
		t.Fatalf("restored data: %q %v", out, err)
	}
	// Destroyed with the profile off: cleanup fails on a volume left.
	r.must(wt, "use", "none")
}

// A network the config drops goes even when that up fails.
func TestFailedUpLeavesNoNetwork(t *testing.T) {
	r := newHolt(t)
	app := trustWorkspace(t, r, "e2efail", "network:\n  egress: {}\n")
	r.must(app, "up")
	if err := os.WriteFile(filepath.Join(app, "compose.yml"), []byte("services:\n  client:\n    image: alpine\n    command: [\"false\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.run(app, "up"); err == nil {
		t.Fatal("up passed with a container that exits")
	}
	nets := func() string {
		out, _ := exec.Command("docker", "network", "ls", "--format", "{{.Name}}", "--filter", "label=com.docker.compose.project=holt-e2efail").Output()
		return string(out)
	}
	if got := nets(); strings.Contains(got, "ingress-mock") {
		t.Fatalf("mock's network is left:\n%s", got)
	}
	r.must(app, "destroy", "--yes")
	if got := nets(); got != "" {
		t.Fatalf("networks left after destroy:\n%s", got)
	}
}

// The first up with intercept restarts what trusts the new CA, not a service
// whose profile is off.
func TestInterceptBesideAProfileOff(t *testing.T) {
	r := newHolt(t)
	app := trustWorkspace(t, r, "e2eintoff", "network:\n  intercept:\n    api.payments.example: { to: mock:80, http: true }\n")
	f, err := os.OpenFile(filepath.Join(app, "compose.yml"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("  extra:\n    image: alpine\n    profiles: [x]\n")
	f.Close()
	r.must(app, "up")
}

// Destroy takes the default network of an instance that got a policy since.
func TestDestroyTakesTheDefaultNetwork(t *testing.T) {
	r := newHolt(t)
	app := trustWorkspace(t, r, "e2edefnet", "")
	approve := func(grant string) {
		if err := os.WriteFile(filepath.Join(r.state, "approved", "e2edefnet.json"), []byte(`{"grants": ["`+grant+`"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	approve("egress * open") // no policy
	r.must(app, "up")
	path := filepath.Join(r.config, "workspaces", "e2edefnet.yml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, "network: { egress: {} }\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	approve("link * *")
	r.must(app, "up")
	r.must(app, "destroy", "--yes")
	out, err := exec.Command("docker", "network", "ls", "-q", "--filter", "label=com.docker.compose.project=holt-e2edefnet").CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("networks left: %s %v", out, err)
	}
}

// An up that fails before it replaces the running containers leaves them on
// the network the new config no longer has.
func TestFailedUpLeavesRunningContainersConnected(t *testing.T) {
	r := newHolt(t)
	svc := "{ image: alpine, init: true, command: [sleep, infinity], networks: [%s] }\n"
	file := func(net string) string {
		s := strings.ReplaceAll(svc, "%s", net)
		return "services:\n  a: " + s + "  b: " + s + "networks: { " + net + ": {} }\n"
	}
	app := repo(t, map[string]string{
		"holt.yml":    "project: e2ekeepnet\npreset: none\ncompose_files: [compose.yml]\n",
		"compose.yml": file("back"),
	})
	r.must(app, "up")
	broken := strings.Replace(file("backend"), "networks: { backend", "  c: { build: { context: ., dockerfile_inline: \"FROM alpine\\nRUN false\" } }\nnetworks: { backend", 1)
	if err := os.WriteFile(filepath.Join(app, "compose.yml"), []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.run(app, "up"); err == nil {
		t.Fatal("up passed with a build that fails")
	}
	if out, err := exec.Command("docker", "exec", "holt-e2ekeepnet-a-1", "ping", "-c1", "-W2", "b").CombinedOutput(); err != nil {
		t.Fatalf("a does not reach b: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(app, "compose.yml"), []byte(file("backend")), 0o644); err != nil {
		t.Fatal(err)
	}
	r.must(app, "up")
	out, err := exec.Command("docker", "network", "ls", "--format", "{{.Name}}", "--filter", "label=com.docker.compose.project=holt-e2ekeepnet").CombinedOutput()
	if err != nil || slices.Contains(strings.Fields(string(out)), "holt-e2ekeepnet_back") {
		t.Fatalf("back is left once up succeeds: %s %v", out, err)
	}
}
