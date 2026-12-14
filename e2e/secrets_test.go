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

// Containers of a scenario get its secret as a file, and with secrets_env
// as an env var too, and the value is in neither compose.yml nor docker inspect.
func TestContainersGetSecrets(t *testing.T) {
	r := newHolt(t)
	const value = "e2e-s3cret-v4lue"
	app := repo(t, map[string]string{
		"holt.yml": `secrets: { values: { X: {} } }
components:
  plain: { preset: none, compose: [plain.yml] }
  envy: { preset: none, compose: [envy.yml], secrets_env: true }
  built: { preset: none, secrets_env: true }
`,
		"plain.yml":  "services:\n  box: { image: alpine:3, command: [sleep, infinity] }\n",
		"envy.yml":   "services:\n  box: { image: alpine:3, command: [sleep, infinity] }\n",
		"Dockerfile": "FROM alpine:3\nCMD [\"sleep\", \"infinity\"]\n",
	})
	if err := os.WriteFile(filepath.Join(app, "holt.local.yml"), []byte("secrets: { values: { X: { value: "+value+" } } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(r.config, "workspaces")
	os.MkdirAll(ws, 0o755)
	os.WriteFile(filepath.Join(ws, "repos.yml"), []byte("app: { path: "+app+" }\n"), 0o644)
	os.WriteFile(filepath.Join(ws, "sec.yml"), []byte(`scenario: sec
components:
  plain: { from: app/plain }
  envy: { from: app/envy }
  built: { from: app/built, compose: { build: ., port: 8080 } }
`), 0o644)

	// Delivering to a container is a grant, so no person means no up.
	if _, err := r.run(app, "up"); err == nil || !strings.Contains(err.Error(), "secret X to plain--box") {
		t.Fatalf("up without approval: %v", err)
	}
	approved := filepath.Join(r.state, "approved")
	os.MkdirAll(approved, 0o755)
	if err := os.WriteFile(filepath.Join(approved, "sec.json"), []byte(`{"grants": ["egress * open", "secret X to built", "secret X to envy--box", "secret X to plain--box"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := r.must(app, "up"); strings.Contains(out, value) {
		t.Fatalf("holt up printed the value: %s", out)
	}

	container := func(svc string) string {
		t.Helper()
		ids := r.docker("container", "label=com.docker.compose.service="+svc)
		if len(ids) != 1 {
			t.Fatalf("containers of %s: %v", svc, ids)
		}
		return ids[0]
	}
	sh := func(id, script string) string {
		t.Helper()
		out, err := exec.Command("docker", "exec", id, "sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("docker exec %s %q: %v\n%s", id, script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	plain, envy, built := container("plain--box"), container("envy--box"), container("built")
	for _, id := range []string{plain, envy, built} {
		if got := sh(id, `cat "$X_FILE"`); got != value {
			t.Fatalf("$X_FILE in %s holds %q", id, got)
		}
		out, err := exec.Command("docker", "inspect", id).Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), value) {
			t.Fatalf("docker inspect %s shows the value", id)
		}
	}
	// The env of what the container runs, past holt __env-exec: PID 1.
	environ := func(id string) string { return sh(id, `tr '\0' '\n' < /proc/1/environ`) }
	for _, id := range []string{envy, built} {
		if e := environ(id); !slices.Contains(strings.Split(e, "\n"), "X="+value) {
			t.Fatalf("secrets_env: no X in %s's env:\n%s", id, e)
		}
		if got := sh(id, "cat /proc/1/cmdline | tr '\\0' ' '"); got != "sleep infinity" {
			t.Fatalf("%s runs %q, not its own command", id, got)
		}
	}
	if strings.Contains(environ(plain), "X="+value) {
		t.Fatal("a container without secrets_env has the value in its env")
	}
	compose, err := os.ReadFile(filepath.Join(r.state, "instances", "sec", "compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(compose), value) {
		t.Fatal("compose.yml holds the value")
	}

	r.must(app, "down")
	if _, err := os.Stat(filepath.Join(r.state, "instances", "sec", "secrets")); !os.IsNotExist(err) {
		t.Fatalf("holt down left the secret files: %v", err)
	}
}
