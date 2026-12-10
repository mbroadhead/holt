//go:build e2e

package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeServicesRunWithoutDocker(t *testing.T) {
	for _, tool := range []string{"postgres@16", "redis@7"} {
		if err := exec.Command("mise", "where", tool).Run(); err != nil {
			t.Skipf("mise has no %s installed: mise install %s", tool, tool)
		}
	}
	r := newHolt(t)
	main := repo(t, map[string]string{"holt.yml": "project: e2enat\npreset: none\nservices:\n  postgres: { driver: native }\n  redis: { driver: native }\n"})
	r.env = []string{"DOCKER_HOST=unix:///nonexistent/docker.sock"}

	r.must(main, "up")
	env := r.envOf(main)
	pg, redis := env["PGPORT"], strings.TrimSuffix(strings.TrimPrefix(env["REDIS_URL"], "redis://127.0.0.1:"), "/0")
	if got := r.must(main, "sh", "redis", "--", "redis-cli", "-p", redis, "ping"); got != "PONG" {
		t.Fatalf("redis-cli ping: %q", got)
	}
	if got := r.must(main, "sh", "postgres", "--", "psql", "-h", "127.0.0.1", "-p", pg, "-U", "postgres", "-Atc", "select 1"); got != "1" {
		t.Fatalf("psql: %q", got)
	}

	r.must(main, "down")
	if stillListening(pg) || stillListening(redis) {
		t.Fatal("native service still listening after down")
	}
	r.must(main, "destroy", "--yes")
	if len(r.instances()) > 0 {
		t.Fatal("instance still registered after destroy")
	}
}

func TestSharedPostgresGivesEachWorktreeItsOwnDatabases(t *testing.T) {
	r := newHolt(t)
	main := repo(t, map[string]string{"holt.yml": "project: e2eshr\npreset: none\nservices:\n  postgres: { isolation: shared }\n"})
	wt := worktree(t, main, "feat")
	r.must(main, "up")
	r.must(wt, "up")

	a, b := r.envOf(main), r.envOf(wt)
	if a["PGPORT"] != b["PGPORT"] {
		t.Fatalf("two servers: ports %s and %s", a["PGPORT"], b["PGPORT"])
	}
	if a["HOLT_DATABASE"] == b["HOLT_DATABASE"] {
		t.Fatalf("one database name for both: %s", a["HOLT_DATABASE"])
	}
	// What an app's setup does: create the database DATABASE_URL names.
	for dir, env := range map[string]map[string]string{main: a, wt: b} {
		r.must(dir, "sh", "postgres", "--", "createdb", "-U", "postgres", env["HOLT_DATABASE"]+"_development")
	}

	r.must(wt, "destroy", "--yes")
	dbs := r.sql(main, "select string_agg(datname, ' ' order by datname) from pg_database where not datistemplate")
	if !strings.Contains(dbs, a["HOLT_DATABASE"]+"_development") || strings.Contains(dbs, b["HOLT_DATABASE"]+"_development") {
		t.Fatalf("after destroying the worktree the server holds: %s", dbs)
	}
	if got := len(r.docker("container", "label=dev.holt.instance=e2eshr--postgres-16")); got != 1 {
		t.Fatalf("shared server containers: %d", got)
	}
}

// Under a network policy every container sits on internal networks only,
// and a gateway publishes its ports: all of them, catalog extra ports too.
func TestNetworkPolicyPublishesEveryPort(t *testing.T) {
	r := newHolt(t)
	app := repo(t, map[string]string{
		"holt.yml": "project: e2epolapp\npreset: none\ncompose_files: [compose.yml]\n",
		"compose.yml": `services:
  box:
    image: alpine
    init: true # sh as pid 1 would ignore SIGTERM and hold down for 10 s
    command: ["sh", "-c", "while true; do echo one | nc -l -p 8001; done & while true; do echo two | nc -l -p 8002; done & wait"]
    ports: ["18001:8001", "18002:8002"]
  udp:
    image: alpine/socat:1.8.1.1
    command: ["UDP4-RECVFROM:9000,fork", "SYSTEM:echo pong"]
    ports: ["19000:9000/udp"]
`,
	})
	ws := filepath.Join(r.config, "workspaces")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	// Egress denied everywhere: nothing widens, so nothing needs approving.
	file := "name: e2epol\nmembers:\n  app:\n    path: " + app + "\nservices:\n  mailpit: {}\nnetwork:\n  egress: {}\n"
	if err := os.WriteFile(filepath.Join(ws, "e2epol.yml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	// No links: every container may reach every other, a grant a person
	// approves in a terminal. Stand in for that person.
	approved := filepath.Join(r.state, "approved")
	if err := os.MkdirAll(approved, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(approved, "e2epol.json"), []byte(`{"grants": ["link * *"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.must(app, "up")

	var insts []struct {
		Name  string         `json:"name"`
		Ports map[string]int `json:"ports"`
	}
	if err := json.Unmarshal([]byte(r.must(app, "ls", "--json")), &insts); err != nil || len(insts) != 1 {
		t.Fatalf("holt ls: %v %v", insts, err)
	}
	ports := insts[0].Ports
	for key, want := range map[string]string{"box": "one", "box-8002": "two"} {
		if got := readLine(t, ports[key]); got != want {
			t.Fatalf("port %s (%d) answers %q, want %q", key, ports[key], got, want)
		}
	}
	if got := udpReply(t, ports["udp"], "ping"); got != "pong" {
		t.Fatalf("UDP port %d answers %q, want pong", ports["udp"], got)
	}
	web := r.envOf(app)["MAILPIT_URL"]
	resp, err := http.Get(web + "/api/v1/info")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("mailpit's web inbox %s behind the gateway: %v %v", web, resp, err)
	}
	resp.Body.Close()

	// The containers themselves publish nothing and reach no outside network.
	for _, c := range []string{"holt-e2epol-box-1", "holt-e2epol-udp-1", "holt-e2epol-mailpit-1"} {
		out, err := exec.Command("docker", "inspect", c, "--format", "{{json .HostConfig.PortBindings}} {{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}").Output()
		if err != nil {
			t.Fatalf("%s: %v", c, err)
		}
		bindings, nets, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
		if bindings != "{}" || strings.Contains(nets, "outside") {
			t.Fatalf("%s publishes %s on %s", c, bindings, nets)
		}
	}
}

// A gateway whose forwarder dies exits, and Docker starts it again with all
// of its ports, rather than it running on with one port dead.
func TestGatewayRestartsWhenAForwarderDies(t *testing.T) {
	r := newHolt(t)
	app := repo(t, map[string]string{
		"holt.yml": "project: e2egwapp\npreset: none\ncompose_files: [compose.yml]\n",
		"compose.yml": `services:
  box:
    image: alpine
    init: true # sh as pid 1 would ignore SIGTERM and hold down for 10 s
    command: ["sh", "-c", "while true; do echo one | nc -l -p 8001; done & while true; do echo two | nc -l -p 8002; done & wait"]
    ports: ["18001:8001", "18002:8002"]
`,
	})
	ws := filepath.Join(r.config, "workspaces")
	approved := filepath.Join(r.state, "approved")
	for _, d := range []string{ws, approved} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := "name: e2egw\nmembers:\n  app:\n    path: " + app + "\nnetwork:\n  egress: {}\n"
	if err := os.WriteFile(filepath.Join(ws, "e2egw.yml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(approved, "e2egw.json"), []byte(`{"grants": ["link * *"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.must(app, "up")
	var insts []struct {
		Ports map[string]int `json:"ports"`
	}
	if err := json.Unmarshal([]byte(r.must(app, "ls", "--json")), &insts); err != nil || len(insts) != 1 {
		t.Fatalf("holt ls: %v %v", insts, err)
	}
	ports := insts[0].Ports
	readLine(t, ports["box"])

	const gw = "holt-e2egw-gw-box-1"
	// Only the socat: the shell's own command line holds the same words.
	kill := fmt.Sprintf(`kill $(pgrep -f '^socat TCP-LISTEN:%d,')`, ports["box-8002"])
	if out, err := exec.Command("docker", "exec", gw, "sh", "-c", kill).CombinedOutput(); err != nil {
		t.Fatalf("killing the forwarder: %v\n%s", err, out)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		out, _ := exec.Command("docker", "inspect", gw, "--format", "{{.RestartCount}}").Output()
		if strings.TrimSpace(string(out)) != "0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the gateway did not restart after a forwarder died")
		}
	}
	for key, want := range map[string]string{"box": "one", "box-8002": "two"} {
		if got := readLine(t, ports[key]); got != want {
			t.Fatalf("after the restart port %s answers %q, want %q", key, got, want)
		}
	}
	// The gateway's shell traps SIGTERM: down does not wait out Docker's 10 s.
	start := time.Now()
	r.must(app, "down")
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("holt down took %s", d)
	}
}

// udpReply sends msg to 127.0.0.1:port and returns the reply, retrying
// while the listener starts.
func udpReply(t *testing.T, port int, msg string) string {
	t.Helper()
	var last error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			last = err
			continue
		}
		c.SetDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 64)
		_, err = c.Write([]byte(msg))
		var n int
		if err == nil {
			n, err = c.Read(buf)
		}
		c.Close()
		if err == nil {
			return strings.TrimSpace(string(buf[:n]))
		}
		last = err
	}
	t.Fatalf("UDP 127.0.0.1:%d: %v", port, last)
	return ""
}

// readLine connects to 127.0.0.1:port and returns the first line it sends,
// retrying while the listener starts.
func readLine(t *testing.T, port int) string {
	t.Helper()
	var last error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			last = err
			continue
		}
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		line, err := bufio.NewReader(c).ReadString('\n')
		c.Close()
		if err == nil {
			return strings.TrimSpace(line)
		}
		last = err
	}
	t.Fatalf("127.0.0.1:%d: %v", port, last)
	return ""
}

// An allow-list proxy logs each request, and holt egress log reads it back:
// refused for a host off the list, allowed or failed (offline) for one on it.
func TestEgressLogRecordsProxyDecisions(t *testing.T) {
	r := newHolt(t)
	app := repo(t, map[string]string{
		"holt.yml": "project: e2eegressapp\npreset: none\ncompose_files: [compose.yml]\n",
		"compose.yml": `services:
  box:
    image: alpine
    init: true
    command: ["sleep", "infinity"]
`,
	})
	ws := filepath.Join(r.config, "workspaces")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	file := "name: e2eegress\nmembers:\n  app:\n    path: " + app + "\nnetwork:\n  egress:\n    box: { allow: [example.com] }\n"
	if err := os.WriteFile(filepath.Join(ws, "e2eegress.yml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	approved := filepath.Join(r.state, "approved")
	if err := os.MkdirAll(approved, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(approved, "e2eegress.json"), []byte(`{"grants": ["link * *", "egress box allow example.com"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.must(app, "up")
	for _, u := range []string{"http://nope.test/", "http://example.com/"} {
		exec.Command("docker", "exec", "holt-e2eegress-box-1", "wget", "-q", "-T", "10", "-O", "/dev/null", u).Run() // the log, not the fetch, is under test
	}
	decided := map[string]string{}
	for range 20 { // tinyproxy writes the outcome after the request returns
		decided = map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(r.must(app, "egress", "log", "--json")), "\n") {
			var rec struct{ Container, Host, Decision string }
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Container == "box" {
				decided[rec.Host] = rec.Decision
			}
		}
		if decided["nope.test"] != "" && decided["example.com"] != "pending" && decided["example.com"] != "" {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if decided["nope.test"] != "refused" || (decided["example.com"] != "allowed" && decided["example.com"] != "failed") {
		t.Fatalf("decisions %v", decided)
	}
	if out := r.must(app, "status"); !strings.Contains(out, "refused since up") {
		t.Fatalf("status has no egress counts:\n%s", out)
	}
}
