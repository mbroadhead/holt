package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A Rails checkout with no services in holt.yml, only a hook override.
func railsApp(t *testing.T, holtYML string) string {
	t.Helper()
	main, _ := setup(t)
	os.WriteFile(filepath.Join(main, "Gemfile"), []byte("source 'https://rubygems.org'\n\ngem \"rails\", \"~> 7.2\"\n"), 0o644)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(holtYML), 0o644)
	return main
}

func TestRailsPresetIsDetected(t *testing.T) {
	dir := railsApp(t, "hooks:\n  after_create: [\"echo created >> created.log\"]\n")
	plan, err := Resolve(dir)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Preset.Name != "rails" || len(plan.Services) != 2 {
		t.Fatalf("preset %q services %v", plan.Preset.Name, plan.Services)
	}
	if got := plan.Preset.Processes["web"].Cmd; !strings.Contains(got, "-p $PORT") {
		t.Fatalf("web cmd %q", got)
	}

	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	for range 2 {
		if _, _, err := o.Up(context.Background(), dir); err != nil {
			t.Fatal(err)
		}
	}
	env, _ := os.ReadFile(filepath.Join(dir, ".holt", "env"))
	if !strings.Contains(string(env), "RAILS_DEVELOPMENT_HOSTS=myapp.localhost") {
		t.Fatalf("rails env should allow the instance host:\n%s", env)
	}
	if strings.Contains(string(env), "DATABASE_URL") || !strings.Contains(string(env), "PGPORT=") {
		t.Fatalf("rails env should drop DATABASE_URL and keep PG*:\n%s", env)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "created.log"))
	if string(log) != "created\n" {
		t.Fatalf("after_create should run once, log: %q", log)
	}
	_, vars, err := Env(Target{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vars {
		if v.Key == "DATABASE_URL" {
			t.Fatal("holt env should drop DATABASE_URL too")
		}
	}
}

func TestFailedAfterCreateRunsAgain(t *testing.T) {
	dir := railsApp(t, "hooks:\n  after_create: [\"echo try >> tries.log; test -f ok\"]\n")
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	if _, _, err := o.Up(context.Background(), dir); err == nil {
		t.Fatal("want the hook failure")
	}
	os.WriteFile(filepath.Join(dir, "ok"), nil, 0o644)
	if _, _, err := o.Up(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.Up(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "tries.log"))
	if string(log) != "try\ntry\n" {
		t.Fatalf("tries: %q", log)
	}
}

func TestPresetNoneAndUnknownHook(t *testing.T) {
	dir := railsApp(t, "preset: none\n")
	plan, err := Resolve(dir)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Preset.Name != "" || len(plan.Services) != 0 {
		t.Fatalf("preset none still gave %q %v", plan.Preset.Name, plan.Services)
	}
	os.WriteFile(filepath.Join(dir, "holt.yml"), []byte("hooks:\n  after_crate: [true]\n"), 0o644)
	if _, err := Resolve(dir); err == nil || !strings.Contains(err.Error(), "after_crate") {
		t.Fatalf("got %v", err)
	}
}

func TestRailsWorktreeLinksTheMasterKeyBeforeSetup(t *testing.T) {
	main := railsApp(t, "hooks:\n  after_create: [\"cat config/master.key > seen.txt\"]\n")
	os.WriteFile(filepath.Join(main, ".gitignore"), []byte("config/master.key\n"), 0o644)
	os.MkdirAll(filepath.Join(main, "config"), 0o755)
	os.WriteFile(filepath.Join(main, "config", "master.key"), []byte("secret"), 0o600)
	git(t, main, "add", "Gemfile", "holt.yml", ".gitignore")
	git(t, main, "commit", "-qm", "rails")
	wt := filepath.Join(filepath.Dir(main), "myapp-two")
	git(t, main, "worktree", "add", "-q", "-b", "two", wt)

	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	if _, _, err := o.Up(context.Background(), wt); err != nil {
		t.Fatal(err)
	}
	if seen, _ := os.ReadFile(filepath.Join(wt, "seen.txt")); string(seen) != "secret" {
		t.Fatalf("after_create saw %q", seen)
	}
	os.WriteFile(filepath.Join(main, "holt.local.yml"), []byte("link_files: [../outside]\n"), 0o644)
	if _, err := Resolve(main); err == nil {
		t.Fatal("a link_files path outside the checkout was accepted")
	}
}
