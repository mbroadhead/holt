//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbroadhead/holt/internal/pki"
)

// trustWorkspace is a workspace whose one member runs a mock (whoami, which
// echoes the request) and a client with curl, under network, approved as a
// person would: its links, and intercepting api.payments.example.
func trustWorkspace(t *testing.T, r *holt, name, network string) string {
	t.Helper()
	app := repo(t, map[string]string{
		"holt.yml": "project: " + name + "app\npreset: none\ncompose_files: [compose.yml]\n",
		"compose.yml": `services:
  mock:
    image: traefik/whoami:v1.10
  client:
    image: curlimages/curl:8.11.1
    entrypoint: ["sleep", "infinity"]
    init: true
`,
	})
	ws := filepath.Join(r.config, "workspaces")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	file := "name: " + name + "\nmembers:\n  app:\n    path: " + app + "\n" + network
	if err := os.WriteFile(filepath.Join(ws, name+".yml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	approved := filepath.Join(r.state, "approved")
	if err := os.MkdirAll(approved, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(approved, name+".json"), []byte(`{"grants": ["link * *", "intercept api.payments.example"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return app
}

// routerCA stands in for the CA the router's Caddy makes on its first start.
func routerCA(t *testing.T, r *holt) {
	t.Helper()
	tmp := t.TempDir()
	if _, _, err := pki.CaptureCA(tmp, "router stand-in"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(r.state, "router", "data", "pki", "authorities", "local")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for from, to := range map[string]string{"ca.crt": "root.crt", "ca.key": "root.key"} {
		data, err := os.ReadFile(filepath.Join(tmp, from))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, to), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// curl runs curl in the client container: status, then body. Certificates
// are verified, against the bundle holt mounted.
func curl(t *testing.T, container string, args ...string) (int, string) {
	t.Helper()
	out, _ := exec.Command("docker", append([]string{"exec", container, "curl", "-sS", "-m", "15", "-w", "\n%{http_code}"}, args...)...).CombinedOutput()
	s := strings.TrimSpace(string(out))
	i := strings.LastIndex(s, "\n")
	code := 0
	if i >= 0 {
		for _, c := range s[i+1:] {
			if c >= '0' && c <= '9' {
				code = code*10 + int(c-'0')
			}
		}
		return code, s[:i]
	}
	return code, s
}

func records(t *testing.T, r *holt, dir string, args ...string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(r.must(dir, append([]string{"egress", "log", "-n", "0", "--json"}, args...)...), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil {
			out = append(out, rec)
		}
	}
	return out
}

// An intercepted host answers from the mock, over TLS the client verifies.
func TestInterceptAnswersARealHostFromAMock(t *testing.T) {
	r := newHolt(t)
	routerCA(t, r)
	app := trustWorkspace(t, r, "e2eint", "network:\n  intercept:\n    api.payments.example: { to: mock:80, http: true }\n")
	r.must(app, "up")
	client := "holt-e2eint-client-1"

	code, body := curl(t, client, "https://api.payments.example/v1/charges")
	if code != 200 || !strings.Contains(body, "Host: api.payments.example") || !strings.Contains(body, "X-Forwarded-Proto: https") {
		t.Fatalf("https through intercept: %d\n%s", code, body)
	}
	if code, body = curl(t, client, "http://api.payments.example/plain"); code != 200 || !strings.Contains(body, "GET /plain") {
		t.Fatalf("http through intercept: %d\n%s", code, body)
	}
	if code, _ = curl(t, client, "https://example.com/"); code != 0 {
		t.Fatalf("egress deny let example.com through: %d", code)
	}
	if out := r.must(app, "status"); !strings.Contains(out, "intercept api.payments.example") {
		t.Fatalf("status:\n%s", out)
	}
	var seen []string
	for range 20 {
		seen = nil
		for _, rec := range records(t, r, app) {
			if rec["decision"] == "intercepted" {
				seen = append(seen, rec["path"].(string))
			}
		}
		if len(seen) >= 2 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if strings.Join(seen, " ") != "/v1/charges /plain" {
		t.Fatalf("intercepted requests logged: %v", seen)
	}
}

// Under capture, names the instance answers (the mock, an intercepted host)
// resolve as before; every other name reaches capture, which logs and refuses.
func TestCaptureLogsWhatNothingElseAnswers(t *testing.T) {
	r := newHolt(t)
	routerCA(t, r)
	app := trustWorkspace(t, r, "e2ecap", "network:\n  intercept:\n    api.payments.example: mock:80\n")
	r.must(app, "up") // then turn capture on over running containers
	r.must(app, "up", "--capture")
	client := "holt-e2ecap-client-1"

	if code, body := curl(t, client, "https://api.payments.example/mocked"); code != 200 || !strings.Contains(body, "Host: api.payments.example") {
		t.Fatalf("an intercepted host under capture: %d\n%s", code, body)
	}
	if code, body := curl(t, client, "http://mock/"); code != 200 || !strings.Contains(body, "Hostname") {
		t.Fatalf("a sibling under capture: %d\n%s", code, body)
	}
	// Verified with capture's CA from the bundle: TLS completes, capture refuses.
	if code, body := curl(t, client, "-X", "POST", "https://api.stripe.example/v1/charges"); code != 502 || !strings.Contains(body, "holt capture") {
		t.Fatalf("https to an unknown host: %d\n%s", code, body)
	}
	curl(t, client, "http://smtp.example.org:587/") // another port: the catch-all logs it

	type host struct {
		Host        string   `json:"host"`
		Ports       []int    `json:"ports"`
		Connections int      `json:"connections"`
		Samples     []string `json:"samples"`
		HTTP        bool     `json:"http"`
	}
	var hosts []host
	byName := map[string]host{}
	for range 20 {
		if err := json.Unmarshal([]byte(r.must(app, "capture", "report", "--json")), &hosts); err != nil {
			t.Fatal(err)
		}
		byName = map[string]host{}
		for _, h := range hosts {
			byName[h.Host] = h
		}
		if byName["smtp.example.org"].Connections > 0 && byName["api.stripe.example"].Connections > 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if h := byName["api.stripe.example"]; !h.HTTP || len(h.Samples) == 0 || h.Samples[0] != "POST /v1/charges" {
		t.Fatalf("api.stripe.example: %+v (all: %+v)", h, hosts)
	}
	if h := byName["smtp.example.org"]; len(h.Ports) != 1 || h.Ports[0] != 587 {
		t.Fatalf("smtp.example.org: %+v", h)
	}
	for _, n := range []string{"api.payments.example", "mock"} {
		if _, ok := byName[n]; ok {
			t.Fatalf("capture answered %s, which the instance answers itself", n)
		}
	}
	if out := r.must(app, "capture", "suggest"); !strings.Contains(out, "api.stripe.example: TODO-mock:8080") {
		t.Fatalf("suggest:\n%s", out)
	}
	if out := r.must(app, "status"); !strings.Contains(out, "capture's CA is in the containers' trust bundle") {
		t.Fatalf("status:\n%s", out)
	}

	// Without capture, the bundle drops capture's CA and capture's container goes.
	ca, err := os.ReadFile(filepath.Join(r.state, "instances", "e2ecap", "capture", "ca", "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	r.must(app, "up")
	bundle, err := os.ReadFile(filepath.Join(r.state, "instances", "e2ecap", "ca", "bundle.pem"))
	if err != nil || strings.Contains(string(bundle), strings.TrimSpace(string(ca))) {
		t.Fatalf("capture's CA still in the bundle after a plain up (%v)", err)
	}
	if out, _ := exec.Command("docker", "ps", "-q", "--filter", "name=holt-e2ecap-holt-capture").Output(); len(strings.TrimSpace(string(out))) > 0 {
		t.Fatal("the capture container outlived capture")
	}
	if code, _ := curl(t, client, "https://api.stripe.example/"); code != 0 {
		t.Fatalf("after capture, an unknown host answered %d", code)
	}
}
