//go:build e2e

package e2e

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// caddyDir is a directory holding a caddy binary, or "" with the reason.
func caddyDir() (string, string) {
	if p, err := exec.LookPath("caddy"); err == nil {
		return filepath.Dir(p), ""
	}
	out, err := exec.Command("mise", "where", "caddy").Output()
	if err != nil {
		return "", "no caddy on PATH or in mise"
	}
	return strings.TrimSpace(string(out)), ""
}

func adminAnswers() bool {
	c := http.Client{Timeout: time.Second}
	resp, err := c.Get("http://localhost:2019/config/")
	if err == nil {
		resp.Body.Close()
	}
	return err == nil
}

func routeIDs(t *testing.T) []string {
	t.Helper()
	resp, err := http.Get("http://localhost:2019/config/apps/http/servers/holt/routes")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var routes []struct {
		ID string `json:"@id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&routes); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range routes {
		ids = append(ids, r.ID)
	}
	return ids
}

// portFree: a router can bind port on every address and nothing answers on
// loopback there; a specific 127.0.0.1 bind sits beside a wildcard one and
// wins loopback connections.
func portFree(port string) bool {
	l, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return false
	}
	l.Close()
	for _, host := range []string{"127.0.0.1", "::1"} {
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 200*time.Millisecond); err == nil {
			c.Close()
			return false
		}
	}
	return true
}

// The admin address is the same for every state dir: a holt with another
// HOLT_STATE_DIR must neither route into nor rebuild nor stop the router.
func TestARouterServesOnlyItsOwnStateDir(t *testing.T) {
	dir, why := caddyDir()
	if dir == "" {
		t.Skip(why)
	}
	if adminAnswers() {
		t.Skip("a router already answers on localhost:2019; this test needs to start its own")
	}
	if !portFree("80") && !portFree("8080") {
		t.Skip("ports 80 and 8080 are both taken")
	}
	withCaddy := "PATH=" + dir + ":" + path

	owner := newHolt(t)
	owner.env = []string{withCaddy}
	a := repo(t, map[string]string{"holt.yml": "project: e2erta\npreset: none\nservices:\n  redis: {}\n"})
	owner.must(a, "up")
	t.Cleanup(func() { owner.run(a, "router", "down") }) // runs before owner's cleanup
	if !adminAnswers() {
		t.Fatal("holt up started no router")
	}
	app := serveApp(t, owner.envOf(a)["PORT"])
	defer app.Close()
	if got := fetch(t, &http.Client{Timeout: 5 * time.Second}, "http://127.0.0.1:"+listenPort(t, "holt"), "e2erta.localhost"); got != "hello http" {
		t.Fatalf("over HTTP the route answers %q", got)
	}
	checkHTTPS(t, owner, "e2erta.localhost")
	httpPort := listenPort(t, "holt")
	wantHTTP := "http://e2erta.localhost"
	if httpPort != "80" {
		wantHTTP += ":" + httpPort
	}
	if got := opened(t, owner, a); got != wantHTTP {
		t.Fatalf("holt open opened %q, want %q", got, wantHTTP)
	}
	wantHTTPS := "https://e2erta.localhost"
	if p := listenPort(t, "holt-tls"); p != "443" {
		wantHTTPS += ":" + p
	}
	if got := opened(t, owner, a, "--https"); got != wantHTTPS {
		t.Fatalf("holt open --https opened %q, want %q", got, wantHTTPS)
	}
	out, args, err := trusted(t, owner, a)
	if err != nil || args != "trust --address localhost:2019" {
		t.Fatalf("holt router trust ran caddy %q: %v", args, err)
	}
	if root := filepath.Join(owner.state, "router", "data", "pki", "authorities", "local", "root.crt"); !strings.Contains(out, root) {
		t.Fatalf("holt router trust names no %s:\n%s", root, out)
	}

	other := newHolt(t)
	other.env = []string{withCaddy}
	b := repo(t, map[string]string{"holt.yml": "project: e2ertb\npreset: none\nservices:\n  redis: {}\n"})
	other.must(b, "up") // a warning, not a failure: the instance runs unrouted
	other.must(b, "prune", "--yes")
	if _, err := other.run(b, "router", "down"); err == nil || !strings.Contains(err.Error(), "leaves its routes alone") {
		t.Fatalf("router down from another state dir: %v", err)
	}
	if _, err := other.run(b, "router", "up"); err == nil {
		t.Fatal("router up from another state dir succeeded")
	}
	if _, args, err := trusted(t, other, b); err == nil || args != "" || !strings.Contains(err.Error(), "leaves its routes alone") {
		t.Fatalf("router trust from another state dir ran caddy %q: %v", args, err)
	}
	// doctor names the owner and how to reach or stop its router.
	out, _ = other.run(b, "doctor", "--json") // other checks may fail on this machine
	var checks []struct{ Name, Detail, Fix string }
	if err := json.Unmarshal([]byte(out), &checks); err != nil {
		t.Fatalf("doctor --json: %v\n%s", err, out)
	}
	seen := 0
	for _, c := range checks {
		if c.Name == "router" || c.Name == "https" {
			seen++
		}
		if c.Name == "router" && !strings.Contains(c.Fix, "HOLT_STATE_DIR="+owner.state+" holt router down") {
			t.Fatalf("doctor's router check: %s; fix: %s", c.Detail, c.Fix)
		}
		if c.Name == "https" && !strings.Contains(c.Detail, "another state dir") {
			t.Fatalf("doctor's https check: %s", c.Detail)
		}
	}
	if seen != 2 {
		t.Fatalf("doctor printed %d of the router and https checks:\n%s", seen, out)
	}
	other.must(b, "destroy", "--yes")

	ids := strings.Join(routeIDs(t), " ")
	if !strings.Contains(ids, "holt-e2erta-web") || strings.Contains(ids, "e2ertb") {
		t.Fatalf("routes after the other state dir's up, prune and destroy: %s", ids)
	}
	owner.must(a, "router", "down")
	for deadline := time.Now().Add(5 * time.Second); adminAnswers(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("router still answers after its owner's router down")
		}
	}
}

// A router an older holt started carries no state dir. Only a holt that finds
// its state dir the default way may use it; one with HOLT_STATE_DIR set is
// told how to reach or stop it.
func TestAnUnmarkedRouterIsTheDefaultStateDirs(t *testing.T) {
	dir, why := caddyDir()
	if dir == "" {
		t.Skip(why)
	}
	if adminAnswers() {
		t.Skip("a router already answers on localhost:2019; this test needs to start its own")
	}
	port := "8080"
	if !portFree(port) {
		if port = "80"; !portFree(port) {
			t.Skip("ports 80 and 8080 are both taken")
		}
	}
	// The config an older holt wrote: holt's server, no @id.
	cfg := filepath.Join(t.TempDir(), "caddy.json")
	body := fmt.Sprintf(`{"admin":{"listen":"localhost:2019"},"apps":{"http":{"servers":{"holt":{"listen":[":%s"],"routes":[],"automatic_https":{"disable":true}}}}}}`, port)
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	caddy := exec.Command(filepath.Join(dir, "caddy"), "run", "--config", cfg)
	if err := caddy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { caddy.Process.Kill(); caddy.Wait() })
	for deadline := time.Now().Add(10 * time.Second); !adminAnswers(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("caddy did not answer on localhost:2019")
		}
	}
	withCaddy := "PATH=" + dir + ":" + path

	set := newHolt(t)
	set.env = []string{withCaddy}
	a := repo(t, map[string]string{"holt.yml": "project: e2eolda\npreset: none\nservices:\n  redis: {}\n"})
	out, _ := set.run(a, "doctor", "--json")
	var checks []struct{ Name, Detail, Fix string }
	if err := json.Unmarshal([]byte(out), &checks); err != nil {
		t.Fatalf("doctor --json: %v\n%s", err, out)
	}
	seen := false
	for _, c := range checks {
		if c.Name != "router" {
			continue
		}
		seen = true
		if !strings.Contains(c.Detail, "an older holt's") || !strings.Contains(c.Fix, "unset HOLT_STATE_DIR") {
			t.Fatalf("doctor's router check: %s; fix: %s", c.Detail, c.Fix)
		}
	}
	if !seen {
		t.Fatalf("doctor printed no router check:\n%s", out)
	}
	if _, err := set.run(a, "router", "down"); err == nil || !strings.Contains(err.Error(), "an older holt's") {
		t.Fatalf("router down with HOLT_STATE_DIR set: %v", err)
	}

	def := newDefaultHolt(t)
	def.env = []string{withCaddy}
	b := repo(t, map[string]string{"holt.yml": "project: e2eoldb\npreset: none\nservices:\n  redis: {}\n"})
	def.must(b, "up")
	if ids := strings.Join(routeIDs(t), " "); !strings.Contains(ids, "holt-e2eoldb-web") {
		t.Fatalf("the default state dir did not route into the unmarked router: %s", ids)
	}
	app := serveApp(t, def.envOf(b)["PORT"])
	defer app.Close()
	if got := fetch(t, &http.Client{Timeout: 5 * time.Second}, "http://127.0.0.1:"+port, "e2eoldb.localhost"); got != "hello http" {
		t.Fatalf("over HTTP the route answers %q", got)
	}
	checkHTTPS(t, def, "e2eoldb.localhost")

	// As if 443, 8443 and 9443 were all taken: the router serves no HTTPS.
	req, _ := http.NewRequest(http.MethodDelete, "http://localhost:2019/config/apps/http/servers/holt-tls", nil)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("removing the HTTPS server: %v %v", resp, err)
	}
	record, restore := fake(t, def, "open", "xdg-open")
	_, err := def.run(b, "open", "--https")
	restore()
	if err == nil || !strings.Contains(err.Error(), "serves no HTTPS") || recorded(record) != "" {
		t.Fatalf("holt open --https without HTTPS opened %q: %v", recorded(record), err)
	}
	if got := opened(t, def, b); !strings.HasPrefix(got, "http://e2eoldb.localhost") {
		t.Fatalf("holt open without HTTPS opened %q", got)
	}
	def.must(b, "router", "up") // adds HTTPS back while a port is free
	checkHTTPS(t, def, "e2eoldb.localhost")
	def.must(b, "router", "down")
	for deadline := time.Now().Add(5 * time.Second); adminAnswers(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("router still answers after the default state dir's router down")
		}
	}
}

// serveApp answers on port as the checkout's app would: "hello" and the
// X-Forwarded-Proto the router sent.
func serveApp(t *testing.T, port string) *http.Server {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello %s", r.Header.Get("X-Forwarded-Proto"))
	})}
	go srv.Serve(l)
	return srv
}

// fetch GETs url with the Host header host and returns the body.
func fetch(t *testing.T, c *http.Client, url, host string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Host = host
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET %s (Host %s): %v", url, host, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s (Host %s): %s %s", url, host, resp.Status, body)
	}
	return string(body)
}

// listenPort is the port the router's server listens on, "" with none.
func listenPort(t *testing.T, server string) string {
	t.Helper()
	resp, err := http.Get("http://localhost:2019/config/apps/http/servers/" + server + "/listen")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var addrs []string
	json.NewDecoder(resp.Body).Decode(&addrs)
	if len(addrs) == 0 {
		return ""
	}
	_, port, _ := net.SplitHostPort(addrs[0])
	return port
}

// checkHTTPS: the router serves HTTPS, whether holt started it with HTTPS or
// added it to a router that had none. host is served on the HTTPS port with
// a certificate from the router's own CA, which r's state dir holds, and the
// app sees X-Forwarded-Proto: https.
func checkHTTPS(t *testing.T, r *holt, host string) {
	t.Helper()
	tlsPort := listenPort(t, "holt-tls")
	if tlsPort == "" {
		for _, p := range []string{"443", "8443", "9443"} {
			if portFree(p) {
				t.Fatalf("the router serves no HTTPS, though port %s is free", p)
			}
		}
		t.Skip("the router serves no HTTPS: 443, 8443 and 9443 are all taken")
	}
	url := "https://127.0.0.1:" + tlsPort
	// The first request has Caddy issue the certificate, and write its CA.
	insecure := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{ServerName: host, InsecureSkipVerify: true}}}
	fetch(t, insecure, url, host)
	pem, err := os.ReadFile(filepath.Join(r.state, "router", "data", "pki", "authorities", "local", "root.crt"))
	if err != nil {
		t.Fatalf("the router's root certificate is not in the state dir: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("root.crt holds no certificate")
	}
	verified := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{ServerName: host, RootCAs: roots}}}
	if got := fetch(t, verified, url, host); got != "hello https" {
		t.Fatalf("over HTTPS the route answers %q", got)
	}
}

// fake puts scripts named names first on r's PATH that record their
// arguments instead of acting; it returns the record file and a restore.
func fake(t *testing.T, r *holt, names ...string) (string, func()) {
	t.Helper()
	bin := t.TempDir()
	record := filepath.Join(bin, "args")
	script := "#!/bin/sh\nprintf %s \"$*\" > " + record + "\n"
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	saved := r.env
	r.env = []string{"PATH=" + bin + ":" + path} // a later PATH in saved wins: prefix it too
	for _, e := range saved {
		if p, ok := strings.CutPrefix(e, "PATH="); ok {
			e = "PATH=" + bin + ":" + p
		}
		r.env = append(r.env, e)
	}
	return record, func() { r.env = saved }
}

// recorded is what a fake was run with, or "" when it never ran.
func recorded(record string) string {
	b, _ := os.ReadFile(record)
	return string(b)
}

// opened runs holt open in dir with a fake browser opener and returns the
// URL it was handed; no browser starts.
func opened(t *testing.T, r *holt, dir string, args ...string) string {
	t.Helper()
	record, restore := fake(t, r, "open", "xdg-open")
	defer restore()
	r.must(dir, append([]string{"open"}, args...)...)
	url := recorded(record)
	if url == "" {
		t.Fatalf("holt open %v ran no opener", args)
	}
	return url
}

// trusted runs holt router trust with a fake caddy, so the system keychain
// is never touched; it returns holt's output, the args caddy got, and holt's error.
func trusted(t *testing.T, r *holt, dir string) (string, string, error) {
	t.Helper()
	record, restore := fake(t, r, "caddy")
	defer restore()
	out, err := r.run(dir, "router", "trust")
	return out, recorded(record), err
}

// A repo whose app runs in its own compose files, behind a gateway service:
// web_port points the checkout's route at the gateway's port, and a service
// named web that publishes nothing is allowed.
func TestWebPortRoutesToAComposePort(t *testing.T) {
	dir, why := caddyDir()
	if dir == "" {
		t.Skip(why)
	}
	if adminAnswers() {
		t.Skip("a router already answers on localhost:2019; this test needs to start its own")
	}
	if !portFree("80") && !portFree("8080") {
		t.Skip("ports 80 and 8080 are both taken")
	}
	r := newHolt(t)
	r.env = []string{"PATH=" + dir + ":" + path}
	main := repo(t, map[string]string{
		"holt.yml": "project: e2ewp\npreset: none\ncompose_files: [compose.yml]\nweb_port: gateway\n",
		"compose.yml": `services:
  web:
    image: alpine
    command: sleep 3000
  gateway:
    image: alpine
    command: ["sh", "-c", "while true; do printf 'HTTP/1.0 200 OK\\r\\n\\r\\nrouted' | nc -l -p 80; done"]
    ports: ["8080:80"]
`,
	})
	r.must(main, "up")
	t.Cleanup(func() { r.run(main, "router", "down") }) // runs before r's cleanup
	var insts []struct {
		Ports map[string]int `json:"ports"`
	}
	if err := json.Unmarshal([]byte(r.must(main, "ls", "--json")), &insts); err != nil || len(insts) != 1 {
		t.Fatalf("holt ls: %v %v", insts, err)
	}
	if p := insts[0].Ports; p["web"] == 0 || p["web"] != p["gateway"] {
		t.Fatalf("web is not the gateway's port: %v", p)
	}
	url := "http://127.0.0.1:" + listenPort(t, "holt")
	c := &http.Client{Timeout: 5 * time.Second}
	var got string
	for deadline := time.Now().Add(10 * time.Second); got != "routed" && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Host = "e2ewp.localhost"
		if resp, err := c.Do(req); err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			got = string(body)
		}
	}
	if got != "routed" {
		t.Fatalf("e2ewp.localhost answers %q, want the gateway's routed", got)
	}
}

// routes: reach a compose service's ports and a catalog service's web inbox
// by hostname, each port its own; an entry taken out goes on the next up,
// and down takes the rest.
func TestRoutesReachServices(t *testing.T) {
	dir, why := caddyDir()
	if dir == "" {
		t.Skip(why)
	}
	if adminAnswers() {
		t.Skip("a router already answers on localhost:2019; this test needs to start its own")
	}
	if !portFree("80") && !portFree("8080") {
		t.Skip("ports 80 and 8080 are both taken")
	}
	r := newHolt(t)
	r.env = []string{"PATH=" + dir + ":" + path}
	yml := "project: e2ert\npreset: none\ncompose_files: [compose.yml]\nservices:\n  mailpit: {}\nroutes: { api: [81, 82], mailpit: 8025 }\n"
	main := repo(t, map[string]string{
		"holt.yml": yml,
		"compose.yml": `services:
  api:
    image: alpine
    init: true
    command:
      - sh
      - -c
      - |
        answer() { while true; do printf "HTTP/1.0 200 OK\r\n\r\n$$1" | nc -l -p $$2; done; }
        answer one 81 & answer two 82 & wait
    ports: ["8081:81", "8082:82"]
`,
	})
	r.must(main, "up")
	t.Cleanup(func() { r.run(main, "router", "down") }) // runs before r's cleanup
	url := "http://127.0.0.1:" + listenPort(t, "holt")
	c := &http.Client{Timeout: 5 * time.Second}
	get := func(host string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Host = host
		resp, err := c.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	answers := func(host string, code int, want string) {
		t.Helper()
		var got int
		var body string
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			if got, body = get(host); got == code && strings.Contains(body, want) {
				return
			}
		}
		t.Fatalf("%s answers %d %.200q, want %d %q", host, got, body, code, want)
	}
	answers("api.e2ert.localhost", 200, "one")
	answers("api-82.e2ert.localhost", 200, "two")
	answers("mailpit.e2ert.localhost", 200, "Mailpit")
	if got := r.envOf(main)["HOLT_ROUTE_API_82"]; got != "api-82.e2ert.localhost" {
		t.Fatalf("HOLT_ROUTE_API_82 is %q", got)
	}

	if err := os.WriteFile(filepath.Join(main, "holt.yml"), []byte(strings.Replace(yml, "[81, 82]", "81", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	r.must(main, "up")
	answers("api-82.e2ert.localhost", 404, "No holt instance answers")
	answers("api.e2ert.localhost", 200, "one")
	r.must(main, "down")
	answers("api.e2ert.localhost", 404, "No holt instance answers")
	answers("mailpit.e2ert.localhost", 404, "No holt instance answers")
}
