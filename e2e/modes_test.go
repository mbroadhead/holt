//go:build e2e

package e2e

import (
	"os/exec"
	"strings"
	"testing"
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
	if listening(pg) || listening(redis) {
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
