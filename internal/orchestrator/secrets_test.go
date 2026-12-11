package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretsReachHooksNeverEnvFile(t *testing.T) {
	main, _ := setup(t)
	t.Setenv("HOME", t.TempDir())
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "token")

	// A secret whose source is missing does not stop an up that runs no hook.
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: {}\nsecrets:\n  values:\n    API_TOKEN: { from: \"file:"+src+"\" }\n"), 0o644)
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatalf("up without hooks resolved secrets: %v", err)
	}

	os.WriteFile(src, []byte("tok-123\n"), 0o600)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: {}\nhooks:\n  after_up: [\"echo $API_TOKEN > hook.out\"]\n"+
		"secrets:\n  values:\n    API_TOKEN: { from: \"file:"+src+"\" }\n"), 0o644)
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	if out, _ := os.ReadFile(filepath.Join(main, "hook.out")); strings.TrimSpace(string(out)) != "tok-123" {
		t.Fatalf("hook saw %q", out)
	}
	if env, _ := os.ReadFile(filepath.Join(main, ".holt", "env")); strings.Contains(string(env), "tok-123") || strings.Contains(string(env), "API_TOKEN") {
		t.Fatal(".holt/env holds a secret")
	}
	if sv, err := SecretEnv(ctx, Target{Dir: main}, "test"); err != nil || len(sv) != 1 || sv[0].Value != "tok-123" {
		t.Fatalf("%v %v", sv, err)
	}

	// holt.local.yml may override with a literal; holt.yml may not hold one.
	os.WriteFile(filepath.Join(main, "holt.local.yml"), []byte("secrets:\n  values:\n    API_TOKEN: { value: local }\n"), 0o644)
	if sv, err := SecretEnv(ctx, Target{Dir: main}, "test"); err != nil || sv[0].Value != "local" {
		t.Fatalf("%v %v", sv, err)
	}
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("secrets:\n  values:\n    API_TOKEN: { value: oops }\n"), 0o644)
	if _, err := Resolve(main); err == nil || !strings.Contains(err.Error(), "holt.local.yml") {
		t.Fatalf("literal in holt.yml: %v", err)
	}
}
