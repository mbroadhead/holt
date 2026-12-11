//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/dataset"
)

// An encrypted dataset, downloaded over HTTP and keyed by a secret, loads
// into a compose service's container once: a second up leaves it alone.
func TestDatasetLoadsIntoAServiceOnce(t *testing.T) {
	r := newHolt(t)
	app := repo(t, map[string]string{
		"holt.yml":    "project: e2edsapp\npreset: none\ncompose_files: [compose.yml]\n",
		"compose.yml": "services:\n  box:\n    image: alpine\n    init: true\n    command: sleep 3000\n",
	})
	ws := filepath.Join(r.config, "workspaces")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ws, "e2eds.yml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plain := filepath.Join(r.config, "dump.txt")
	os.WriteFile(plain, []byte("loaded from a dataset\n"), 0o600)
	me := recipient(t, r)
	head := "name: e2eds\nmembers:\n  app: { path: " + app + " }\nnetwork:\n  egress: {}\nsecrets:\n  backends:\n    team: { type: age, file: team.age }\n  recipients: [" + me + "]\n  values:\n    DATA_KEY: { from: team }\n"
	write(head)
	// Approve the secret's source, as a person would in a terminal.
	approved := filepath.Join(r.state, "approved")
	os.MkdirAll(approved, 0o755)
	real, _ := filepath.EvalSymlinks(ws)
	grant := "secret DATA_KEY from team (type age, file " + filepath.Join(real, "team.age") + ", to " + me + ")"
	if err := os.WriteFile(filepath.Join(approved, "e2eds.json"), []byte(`{"grants": ["link * *", "`+grant+`"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.must(app, "dataset", "keygen", "DATA_KEY", "--to", "team")
	out := r.must(app, "dataset", "encrypt", plain, "--key", "DATA_KEY", "-o", filepath.Join(r.config, "dump.txt.age"))
	sum := strings.TrimPrefix(out, "sha256: ")
	data, _ := os.ReadFile(filepath.Join(r.config, "dump.txt.age"))
	if got := sha256.Sum256(data); hex.EncodeToString(got[:]) != sum {
		t.Fatalf("encrypt printed %q", out)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(data) }))
	defer srv.Close()
	write(head + "datasets:\n  dump:\n    url: " + srv.URL + "/dump.txt.age\n    sha256: " + sum + "\n    key: DATA_KEY\n    service: box\n    run: cat >> /tmp/loaded\n")

	r.must(app, "up")
	r.must(app, "up")
	got, err := exec.Command("docker", "exec", "holt-e2eds-box-1", "cat", "/tmp/loaded").Output()
	if err != nil || string(got) != "loaded from a dataset\n" {
		t.Fatalf("the container holds %q (%v), want the dataset once", got, err)
	}
	if log := r.must(app, "secret", "log", "--json"); !strings.Contains(log, "dataset dump") {
		t.Fatalf("no audit entry for the dataset's key: %s", log)
	}
}

// recipient gives the test holt an age key of its own, never the
// developer's, and returns its public key.
func recipient(t *testing.T, r *holt) string {
	t.Helper()
	id, pub, err := dataset.Keygen()
	if err != nil {
		t.Fatal(err)
	}
	r.env = append(r.env, "HOLT_AGE_KEY="+id)
	return pub
}
