//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Turning a component on or off leaves the others' containers running as
// they are, still reaching each other by name: under a network policy, whose
// networks sort among each other, too.
// Destroy then removes the volumes of the one that is off: cleanup checks.
func TestOnlyLeavesOtherComponentsRunning(t *testing.T) {
	r := newHolt(t)
	box := "{ image: alpine, init: true, command: [sleep, infinity] }"
	app := repo(t, map[string]string{
		"holt.yml": "components:\n  a: { compose: [a.yml] }\n  b: { compose: [b.yml] }\n  c: { compose: [c.yml] }\n",
		"a.yml":    "services:\n  box: " + box + "\n  peer: " + box + "\n",
		"b.yml":    "services:\n  box: { image: alpine, init: true, command: [sleep, infinity], volumes: [\"data:/data\"] }\nvolumes:\n  data: {}\n",
		"c.yml":    "services:\n  box: " + box + "\n  peer: " + box + "\n",
	})
	ws := filepath.Join(r.config, "workspaces")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"repos.yml":   "app: { path: " + app + " }\n",
		"e2eonly.yml": "scenario: e2eonly\ncomponents:\n  a: { from: app/a }\n  b: { from: app/b, start: manual }\n  c: { from: app/c }\nnetwork: { egress: {} }\n",
	} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	approved := filepath.Join(r.state, "approved") // stands in for a person's holt approve
	if err := os.MkdirAll(approved, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(approved, "e2eonly.json"), []byte(`{"grants": ["link a--box a--peer", "link c--box c--peer"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	started := func() string {
		t.Helper()
		out, err := exec.Command("docker", "inspect", "--format", "{{.Name}} {{.State.Status}} {{.State.StartedAt}}",
			"holt-e2eonly-a--box-1", "holt-e2eonly-a--peer-1", "holt-e2eonly-c--box-1", "holt-e2eonly-c--peer-1").CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		for _, c := range []string{"a", "c"} {
			if out, err := exec.Command("docker", "exec", "holt-e2eonly-"+c+"--box-1", "ping", "-c1", "-W2", "peer").CombinedOutput(); err != nil {
				t.Errorf("%s: box does not reach peer: %v\n%s", c, err, out)
			}
		}
		return string(out)
	}
	r.must(app, "up")
	was := started()
	r.must(app, "up", "--only", "b")
	if now := started(); now != was {
		t.Fatalf("up --only b touched the others:\n%s\nwas\n%s", now, was)
	}
	r.must(app, "down", "--only", "b")
	if now := started(); now != was {
		t.Fatalf("down --only b touched the others:\n%s\nwas\n%s", now, was)
	}
	if out, _ := exec.Command("docker", "ps", "-aq", "--filter", "name=holt-e2eonly-b--").Output(); strings.TrimSpace(string(out)) != "" {
		t.Fatalf("b still has containers: %s", out)
	}
}

// A component takes its links with it: another linked to the same one starts
// in its place, whatever subnets the first had.
func TestOnlySwapsLinkedComponents(t *testing.T) {
	r := newHolt(t)
	box := "services:\n  box: { image: alpine, init: true, command: [sleep, infinity] }\n"
	app := repo(t, map[string]string{
		"holt.yml": "components:\n  a: { compose: [a.yml], provides: { tcp: { service: box, port: 80, kind: tcp } } }\n" +
			"  b: { compose: [b.yml], needs: { A: { kind: tcp } } }\n  c: { compose: [c.yml], needs: { A: { kind: tcp } } }\n",
		"a.yml": box, "b.yml": box, "c.yml": box,
	})
	ws := filepath.Join(r.config, "workspaces")
	approved := filepath.Join(r.state, "approved")
	for _, dir := range []string{ws, approved} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		filepath.Join(ws, "repos.yml"): "app: { path: " + app + " }\n",
		filepath.Join(ws, "e2eswap.yml"): "scenario: e2eswap\ncomponents:\n  a: { from: app/a }\n  b: { from: app/b, start: manual }\n  c: { from: app/c, start: manual }\n" +
			"wire:\n  b.A: a.tcp\n  c.A: a.tcp\nnetwork: { egress: {} }\n",
		filepath.Join(approved, "e2eswap.json"): `{"grants": ["link b--box a--box", "link a--box b--box", "link c--box a--box", "link a--box c--box"], "approved": "2026-01-01T00:00:00Z"}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.must(app, "up")
	r.must(app, "up", "--only", "b")
	r.must(app, "down", "--only", "b")
	r.must(app, "up", "--only", "c")
	if out, err := exec.Command("docker", "exec", "holt-e2eswap-c--box-1", "ping", "-c1", "-W2", "a--box").CombinedOutput(); err != nil {
		t.Fatalf("c does not reach a: %v\n%s", err, out)
	}
}
