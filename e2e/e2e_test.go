//go:build e2e

// Package e2e runs the holt binary against real Docker (and mise, for the
// native driver) in throwaway git repos, each test with its own state and
// config dirs. Run: go test -tags e2e ./e2e/
//
// Every test ends by destroying its instances, pruning, and failing if any
// container or volume labeled with its state dir is left.
package e2e

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	bin  string // the holt binary under test
	path string // PATH for holt: docker, git and mise, never caddy
)

func TestMain(m *testing.M) {
	code, err := setup(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func setup(m *testing.M) (int, error) {
	if err := exec.Command("docker", "info").Run(); err != nil {
		return 0, fmt.Errorf("docker is not reachable: %w", err)
	}
	dir, err := os.MkdirTemp("", "holt-e2e-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	bin = filepath.Join(dir, "holt")
	build := exec.Command("go", "build", "-o", bin, "./cmd/holt")
	build.Dir = ".."
	// Static, as releases are, so secrets_env can run it inside containers.
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("go build: %v\n%s", err, out)
	}
	tools := filepath.Join(dir, "bin")
	if err := os.Mkdir(tools, 0o755); err != nil {
		return 0, err
	}
	for _, name := range []string{"docker", "git", "mise"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue // mise is optional: native tests skip without it
		}
		// docker's own dir too, for docker-credential-* helpers.
		matches, _ := filepath.Glob(filepath.Join(filepath.Dir(p), name+"*"))
		for _, m := range matches {
			os.Symlink(m, filepath.Join(tools, filepath.Base(m)))
		}
	}
	// No caddy here: a test that wants a router puts it on PATH itself.
	path = tools + ":/usr/bin:/bin:/usr/sbin:/sbin"
	return m.Run(), nil
}

// holt is one test's isolated holt: its own state and config dirs.
type holt struct {
	t      *testing.T
	state  string
	config string
	env    []string // extra env for every command
	xdg    string   // set: state comes from XDG_STATE_HOME, not HOLT_STATE_DIR
}

func newHolt(t *testing.T) *holt {
	r := &holt{t: t, state: realDir(t, t.TempDir()), config: realDir(t, t.TempDir())}
	t.Cleanup(r.cleanup)
	return r
}

// newDefaultHolt is a holt that finds its state dir the default way, without
// HOLT_STATE_DIR: under a throwaway XDG_STATE_HOME, never the real one.
func newDefaultHolt(t *testing.T) *holt {
	xdg := realDir(t, t.TempDir())
	r := &holt{t: t, xdg: xdg, state: filepath.Join(xdg, "holt"), config: realDir(t, t.TempDir())}
	t.Cleanup(r.cleanup)
	return r
}

func realDir(t *testing.T, dir string) string {
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (r *holt) run(dir string, args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	state := "HOLT_STATE_DIR=" + r.state
	if r.xdg != "" {
		state = "XDG_STATE_HOME=" + r.xdg
	}
	cmd.Env = append([]string{
		"HOME=" + os.Getenv("HOME"),
		"PATH=" + path,
		state,
		"HOLT_CONFIG_DIR=" + r.config,
	}, r.env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("holt %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), err
}

func (r *holt) must(dir string, args ...string) string {
	r.t.Helper()
	out, err := r.run(dir, args...)
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *holt) envOf(dir string) map[string]string {
	r.t.Helper()
	var env map[string]string
	if err := json.Unmarshal([]byte(r.must(dir, "env", "--format", "json")), &env); err != nil {
		r.t.Fatal(err)
	}
	return env
}

// sql runs one statement with psql in the checkout's postgres and returns
// its unaligned output.
func (r *holt) sql(dir, stmt string) string {
	r.t.Helper()
	return r.must(dir, "sh", "postgres", "--", "psql", "-U", "postgres", "-Atc", stmt)
}

func (r *holt) instances() []string {
	out, err := r.run(r.state, "ls", "--json")
	if err != nil {
		r.t.Errorf("holt ls: %v", err)
		return nil
	}
	var rows []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		r.t.Errorf("holt ls --json: %v\n%s", err, out)
	}
	var names []string
	for _, row := range rows {
		names = append(names, row.Name)
	}
	return names
}

// docker lists what docker holds with this test's state label.
func (r *holt) docker(kind string, filters ...string) []string {
	r.t.Helper()
	args := []string{kind, "ls", "-q", "--filter", "label=dev.holt.state=" + r.state}
	if kind == "container" {
		args = append(args, "--all")
	}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		r.t.Fatalf("docker %v: %v", args, err)
	}
	return strings.Fields(string(out))
}

func (r *holt) volumeNames(filters ...string) []string {
	r.t.Helper()
	args := []string{"volume", "ls", "--format", "{{.Name}}", "--filter", "label=dev.holt.state=" + r.state}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		r.t.Fatalf("docker %v: %v", args, err)
	}
	return strings.Fields(string(out))
}

// cleanup destroys what the test left, prunes, and fails on any leftover,
// which it then removes so one failure never leaks into later runs.
func (r *holt) cleanup() {
	r.env = nil // destroy with Docker reachable
	for _, name := range r.instances() {
		if _, err := r.run(r.state, "destroy", "--yes", "--instance", name); err != nil {
			r.t.Errorf("cleanup: %v", err)
		}
	}
	if _, err := r.run(r.state, "prune", "--yes"); err != nil {
		r.t.Errorf("cleanup: %v", err)
	}
	if left := r.docker("container"); len(left) > 0 {
		r.t.Errorf("containers left after destroy and prune: %v", left)
		exec.Command("docker", append([]string{"rm", "-f"}, left...)...).Run()
	}
	if left := r.volumeNames(); len(left) > 0 {
		r.t.Errorf("volumes left after destroy and prune: %v", left)
		exec.Command("docker", append([]string{"volume", "rm", "-f"}, left...)...).Run()
	}
}

// repo makes a committed git repo with files and returns its path.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := realDir(t, t.TempDir())
	git(t, dir, "init", "-q", "-b", "main")
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "init")
	return dir
}

// worktree adds a worktree of main on a new branch and returns its path.
func worktree(t *testing.T, main, branch string) string {
	t.Helper()
	wt := filepath.Join(realDir(t, t.TempDir()), branch)
	git(t, main, "worktree", "add", "-q", "-b", branch, wt)
	return wt
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// stillListening: something still accepts on port 5s after a stop returned.
// Docker Desktop's port forwarder can accept for a moment after its container stops.
func stillListening(port string) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second)
		if err != nil {
			return false
		}
		c.Close()
	}
	return true
}
