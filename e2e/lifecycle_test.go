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

func TestWorktreesKeepSeparateData(t *testing.T) {
	r := newHolt(t)
	main := repo(t, map[string]string{"holt.yml": "project: e2eiso\npreset: none\nservices:\n  postgres: {}\n  redis: {}\n"})
	wt := worktree(t, main, "feat")
	r.must(main, "up")
	r.must(wt, "up")

	a, b := r.envOf(main), r.envOf(wt)
	for _, k := range []string{"PGPORT", "REDIS_URL", "HOLT_INSTANCE"} {
		if a[k] == "" || a[k] == b[k] {
			t.Fatalf("%s: main %q, worktree %q", k, a[k], b[k])
		}
	}

	r.sql(main, "create table only_main(x int)")
	const has = "select count(*) from pg_tables where tablename = 'only_main'"
	if got := r.sql(wt, has); got != "0" {
		t.Fatalf("worktree sees main's table: %s", got)
	}

	r.must(main, "down")
	if stillListening(a["PGPORT"]) {
		t.Fatal("postgres still listening after down")
	}
	r.must(main, "up")
	if got := r.sql(main, has); got != "1" {
		t.Fatalf("down lost main's data: %s", got)
	}
	if r.envOf(main)["PGPORT"] != a["PGPORT"] {
		t.Fatal("port changed across down and up")
	}

	r.must(wt, "destroy", "--yes")
	if left := r.docker("volume", "label=dev.holt.instance=e2eiso-feat"); len(left) > 0 {
		t.Fatalf("worktree volumes left after destroy: %v", left)
	}
	if got := r.sql(main, has); got != "1" {
		t.Fatalf("destroying the worktree touched main: %s", got)
	}
}

func TestPruneRemovesAGoneWorktree(t *testing.T) {
	r := newHolt(t)
	main := repo(t, map[string]string{"holt.yml": "project: e2eprune\npreset: none\nservices:\n  redis: {}\n"})
	wt := worktree(t, main, "gone")
	r.must(wt, "up")
	git(t, main, "worktree", "remove", "--force", wt)

	plan := r.must(main, "prune")
	if !strings.Contains(plan, "e2eprune-gone") {
		t.Fatalf("prune dry run does not list the gone worktree:\n%s", plan)
	}
	if len(r.docker("container", "label=dev.holt.instance=e2eprune-gone")) == 0 {
		t.Fatal("dry run removed containers")
	}
	r.must(main, "prune", "--yes")
	if slices.Contains(r.instances(), "e2eprune-gone") {
		t.Fatal("instance still registered after prune")
	}
	if left := append(r.docker("container", "label=dev.holt.instance=e2eprune-gone"), r.docker("volume", "label=dev.holt.instance=e2eprune-gone")...); len(left) > 0 {
		t.Fatalf("left after prune: %v", left)
	}
}

func TestSnapshotFillsANewWorktree(t *testing.T) {
	r := newHolt(t)
	main := repo(t, map[string]string{"holt.yml": "project: e2esnap\npreset: none\nservices:\n  postgres: {}\n"})
	r.must(main, "up")
	r.sql(main, "create table seeded(x int)")
	r.must(main, "snapshot")

	wt := worktree(t, main, "feat")
	r.must(wt, "up")
	if got := r.sql(wt, "select count(*) from pg_tables where tablename = 'seeded'"); got != "1" {
		t.Fatalf("new worktree not restored from the snapshot: %s", got)
	}
	// Restored, not shared: the worktree's writes stay its own.
	r.sql(wt, "create table only_wt(x int)")
	if got := r.sql(main, "select count(*) from pg_tables where tablename = 'only_wt'"); got != "0" {
		t.Fatalf("main sees the worktree's table: %s", got)
	}

	if len(r.docker("volume", "label=dev.holt.snapshot")) == 0 {
		t.Fatal("no snapshot volume")
	}
	r.must(main, "snapshot", "rm", "e2esnap")
	if left := r.docker("volume", "label=dev.holt.snapshot"); len(left) > 0 {
		t.Fatalf("snapshot volumes left after snapshot rm: %v", left)
	}
	if got := r.sql(wt, "select count(*) from pg_tables where tablename = 'seeded'"); got != "1" {
		t.Fatalf("snapshot rm took the worktree's data: %s", got)
	}
}

func TestComposeFilesVolumesBelongToTheInstance(t *testing.T) {
	r := newHolt(t)
	main := repo(t, map[string]string{
		"holt.yml": "project: e2ecf\npreset: none\ncompose_files: [compose.yml]\n",
		// A fixed volume name would put both instances on one volume.
		"compose.yml": "services:\n  box:\n    image: alpine\n    command: sleep 3000\n    ports: [\"8080:80\"]\n    volumes: [data:/d]\nvolumes:\n  data:\n    name: e2ecf-fixed\n",
	})
	wt := worktree(t, main, "feat")
	r.must(main, "up")
	r.must(wt, "up")

	vols := r.volumeNames()
	slices.Sort(vols)
	if want := []string{"holt-e2ecf-feat_data", "holt-e2ecf_data"}; !slices.Equal(vols, want) {
		t.Fatalf("volumes %v, want %v", vols, want)
	}
	if out, _ := exec.Command("docker", "volume", "ls", "-q", "--filter", "name=e2ecf-fixed").Output(); len(out) > 0 {
		t.Fatal("the file's fixed volume name was used")
	}
	// The file's 8080 moves to an allocated loopback port per instance.
	for _, inst := range []string{"holt-e2ecf-box-1", "holt-e2ecf-feat-box-1"} {
		out, err := exec.Command("docker", "port", inst, "80").Output()
		if err != nil || !strings.HasPrefix(string(out), "127.0.0.1:") || strings.Contains(string(out), ":8080") {
			t.Fatalf("%s publishes %q (%v)", inst, out, err)
		}
	}

	r.must(wt, "destroy", "--yes")
	if vols := r.volumeNames(); !slices.Equal(vols, []string{"holt-e2ecf_data"}) {
		t.Fatalf("after destroying the worktree: %v", vols)
	}
}

func TestComposeFilesNetworksAndProfiles(t *testing.T) {
	r := newHolt(t)
	main := repo(t, map[string]string{
		"holt.yml": "project: e2enet\npreset: none\ncompose_files: [compose.yml]\ncompose_profiles: [debug]\n",
		// An external network with a fixed name, as a repo's own stack may join
		// one: it does not even exist here, and each instance gets its own.
		"compose.yml": `services:
  box:
    image: alpine
    command: sleep 3000
    networks: [sealed]
  extra:
    image: alpine
    command: sleep 3000
    profiles: [debug]
    networks: [sealed]
  never:
    image: alpine
    command: sleep 3000
    profiles: [other]
networks:
  sealed:
    name: e2enet-sealed
    external: true
`,
	})
	wt := worktree(t, main, "feat")
	r.must(main, "up")
	r.must(wt, "up")

	for _, c := range []struct{ project, network string }{{"holt-e2enet", "holt-e2enet_sealed"}, {"holt-e2enet-feat", "holt-e2enet-feat_sealed"}} {
		for _, svc := range []string{"box", "extra"} {
			out, err := exec.Command("docker", "inspect", c.project+"-"+svc+"-1", "--format", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}").Output()
			if err != nil {
				t.Fatalf("%s-%s: %v", c.project, svc, err)
			}
			if got := strings.TrimSpace(string(out)); got != c.network {
				t.Fatalf("%s-%s is on %q, want %s", c.project, svc, got, c.network)
			}
		}
		if exec.Command("docker", "inspect", c.project+"-never-1").Run() == nil {
			t.Fatalf("%s runs a service of a profile not turned on", c.project)
		}
	}
	// Within an instance the services reach each other by name.
	if out, err := exec.Command("docker", "exec", "holt-e2enet-extra-1", "ping", "-c1", "-W2", "box").CombinedOutput(); err != nil {
		t.Fatalf("extra cannot reach box: %v\n%s", err, out)
	}
	if exec.Command("docker", "network", "inspect", "e2enet-sealed").Run() == nil {
		t.Fatal("the file's fixed network name was created")
	}

	r.must(wt, "destroy", "--yes")
	r.must(main, "destroy", "--yes")
	if out, _ := exec.Command("docker", "network", "ls", "-q", "--filter", "name=holt-e2enet").Output(); len(out) > 0 {
		t.Fatalf("networks left after destroy: %s", out)
	}
}

// A compose_files volume, such as a repo's own database, goes into a
// snapshot only once a person approves; new worktrees then start from it.
func TestSnapshotCopiesComposeFilesVolumesOnceApproved(t *testing.T) {
	r := newHolt(t)
	main := repo(t, map[string]string{
		"holt.yml":    "project: e2escf\npreset: none\ncompose_files: [compose.yml]\n",
		"compose.yml": "services:\n  box:\n    image: alpine\n    command: sleep 3000\n    volumes: [data:/d]\nvolumes:\n  data: {}\n",
	})
	r.must(main, "up")
	if out, err := exec.Command("docker", "exec", "holt-e2escf-box-1", "sh", "-c", "echo main > /d/marker").CombinedOutput(); err != nil {
		t.Fatalf("writing main's data: %v\n%s", err, out)
	}

	// No terminal here, so nobody to ask: refused, and nothing copied.
	if _, err := r.run(main, "snapshot"); err == nil || !strings.Contains(err.Error(), "snapshot volume data") {
		t.Fatalf("snapshot without approval: %v", err)
	}
	if left := r.docker("volume", "label=dev.holt.snapshot"); len(left) > 0 {
		t.Fatalf("refused snapshot left volumes: %v", left)
	}

	// Stand in for the person who runs holt approve in a terminal.
	approved := filepath.Join(r.state, "approved", "e2escf.json")
	if err := os.WriteFile(approved, []byte(`{"grants": ["egress * open", "snapshot volume data"], "approved": "2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := r.must(main, "snapshot"); !strings.Contains(out, "data") {
		t.Fatalf("snapshot output names no data volume: %s", out)
	}
	if out := r.must(main, "snapshot", "ls"); !strings.Contains(out, "data") {
		t.Fatalf("snapshot ls names no data volume: %s", out)
	}

	wt := worktree(t, main, "feat")
	r.must(wt, "up")
	out, err := exec.Command("docker", "exec", "holt-e2escf-feat-box-1", "cat", "/d/marker").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "main" {
		t.Fatalf("worktree's data volume not restored from the snapshot: %q %v", out, err)
	}
	// Restored, not shared.
	exec.Command("docker", "exec", "holt-e2escf-feat-box-1", "sh", "-c", "echo wt > /d/marker").Run()
	if out, _ := exec.Command("docker", "exec", "holt-e2escf-box-1", "cat", "/d/marker").Output(); strings.TrimSpace(string(out)) != "main" {
		t.Fatalf("main sees the worktree's write: %q", out)
	}
	// holt up rewrites the approval file; the snapshot grant must survive it.
	r.must(main, "up")
	if data, _ := os.ReadFile(approved); !strings.Contains(string(data), "snapshot volume data") {
		t.Fatalf("holt up dropped the snapshot grant:\n%s", data)
	}
}
