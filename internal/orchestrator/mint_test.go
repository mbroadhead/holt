package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/secrets"
)

func TestMintedSecretLivesUntilDestroy(t *testing.T) {
	main, _ := setup(t)
	t.Setenv("HOME", t.TempDir())
	if _, _, _, err := secrets.Keygen(config.Dir()); err != nil {
		t.Fatal(err)
	}
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(`services:
  postgres: {}
secrets:
  values:
    GH_TOKEN:
      mint: "echo minted >> mint.log; echo tok-$HOLT_INSTANCE-$PGPORT"
      revoke: "echo $GH_TOKEN >> revoked.log"
`), 0o644)
	inst, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	want := "tok-" + inst.Name + "-"
	var first string
	for range 2 {
		sv, err := SecretEnv(ctx, Target{Dir: main}, "test")
		if err != nil || len(sv) != 1 || !strings.HasPrefix(sv[0].Value, want) || sv[0].Value == want {
			t.Fatalf("%v %v", sv, err)
		}
		first = sv[0].Value
	}
	if log, _ := os.ReadFile(filepath.Join(main, "mint.log")); strings.Count(string(log), "minted") != 1 {
		t.Fatalf("minted %q times", log)
	}
	if _, err := o.Destroy(ctx, Target{Dir: main}); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(filepath.Join(main, "revoked.log")); strings.TrimSpace(string(log)) != first {
		t.Fatalf("revoked %q, want %q", log, first)
	}
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	if _, err := SecretEnv(ctx, Target{Dir: main}, "test"); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(filepath.Join(main, "mint.log")); strings.Count(string(log), "minted") != 2 {
		t.Fatalf("a new instance did not mint its own: %q", log)
	}

	// A revoke that fails stops destroy before anything is deleted.
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: {}\nsecrets:\n  values:\n    GH_TOKEN: { mint: \"echo x\", revoke: \"exit 3\" }\n"), 0o644)
	if _, err := o.Destroy(ctx, Target{Dir: main}); err == nil || !strings.Contains(err.Error(), "revoke") {
		t.Fatalf("destroy with a failing revoke: %v", err)
	}
	if _, err := Find(Target{Dir: main}); err != nil {
		t.Fatal("instance gone after a failed revoke")
	}
	for _, bad := range []string{"{ mint: x, from: file }", "{ revoke: x, from: file }"} {
		os.WriteFile(filepath.Join(main, "holt.yml"), []byte("secrets:\n  values:\n    GH_TOKEN: "+bad+"\n"), 0o644)
		if _, err := Resolve(main); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}

// A minted value that fails looks_like is revoked and not kept, so the next
// up mints again instead of failing on the same value forever.
func TestMintRefusedIsRevokedNotKept(t *testing.T) {
	main, _ := setup(t)
	t.Setenv("HOME", t.TempDir())
	if _, _, _, err := secrets.Keygen(config.Dir()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(`services:
  postgres: {}
secrets:
  values:
    GH_TOKEN:
      mint: "echo minted >> mint.log; echo rk_bad"
      revoke: "echo $GH_TOKEN >> revoked.log"
      looks_like: ^sk_
`), 0o644)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := SecretEnv(ctx, Target{Dir: main}, "test"); err == nil || !strings.Contains(err.Error(), "does not look like") {
			t.Fatalf("bad minted value accepted: %v", err)
		}
	}
	if log, _ := os.ReadFile(filepath.Join(main, "mint.log")); strings.Count(string(log), "minted") != 2 {
		t.Fatalf("minted %q times, want a fresh mint each try", log)
	}
	if log, _ := os.ReadFile(filepath.Join(main, "revoked.log")); string(log) != "rk_bad\nrk_bad\n" {
		t.Fatalf("revoked %q", log)
	}
}

// A worktree's branch renamed after up: destroy still revokes what its
// instance minted, and exec mints under the instance targeted.
func TestMintFollowsTheInstanceNotTheBranch(t *testing.T) {
	main, _ := setup(t)
	t.Setenv("HOME", t.TempDir())
	if _, _, _, err := secrets.Keygen(config.Dir()); err != nil {
		t.Fatal(err)
	}
	wt := main + "-mintb"
	git(t, main, "worktree", "add", "-q", "-b", "mintb", wt)
	os.WriteFile(filepath.Join(wt, "holt.yml"), []byte(`services:
  postgres: {}
secrets:
  values:
    GH_TOKEN:
      mint: "echo tok-$HOLT_INSTANCE"
      revoke: "echo $GH_TOKEN >> `+filepath.Join(main, "revoked.log")+`"
`), 0o644)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	inst, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	git(t, wt, "branch", "-m", "mintb2")
	sv, err := SecretEnv(ctx, Target{Instance: inst.Name}, "test")
	if err != nil || len(sv) != 1 || sv[0].Value != "tok-"+inst.Name {
		t.Fatalf("minted for another instance: %v %v", sv, err)
	}
	if _, err := o.Destroy(ctx, Target{Instance: inst.Name}); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(filepath.Join(main, "revoked.log")); strings.TrimSpace(string(log)) != "tok-"+inst.Name {
		t.Fatalf("revoked %q after the branch was renamed", log)
	}
}

// A worktree switched to another branch after up: that branch's config is
// not the instance's, so destroy runs none of its revoke commands.
func TestRevokeSkipsAnotherBranchesConfig(t *testing.T) {
	main, _ := setup(t)
	t.Setenv("HOME", t.TempDir())
	if _, _, _, err := secrets.Keygen(config.Dir()); err != nil {
		t.Fatal(err)
	}
	wt := main + "-mintc"
	git(t, main, "worktree", "add", "-q", "-b", "mintc", wt)
	os.WriteFile(filepath.Join(wt, "holt.yml"), []byte(`services:
  postgres: {}
secrets:
  values:
    GH_TOKEN:
      mint: "echo tok-$HOLT_INSTANCE"
      revoke: "echo $GH_TOKEN >> `+filepath.Join(main, "revoked.log")+`"
`), 0o644)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	inst, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SecretEnv(ctx, Target{Instance: inst.Name}, "test"); err != nil {
		t.Fatal(err)
	}
	git(t, wt, "add", "holt.yml")
	git(t, wt, "commit", "-qm", "mint")
	git(t, wt, "switch", "-q", "-c", "other")
	git(t, wt, "branch", "-q", "-D", "mintc") // merged and deleted: still no rename
	if _, err := SecretEnv(ctx, Target{Instance: inst.Name}, "test"); err == nil || !strings.Contains(err.Error(), "would be minted") {
		t.Fatalf("minted with another branch's config: %v", err)
	}
	if _, err := o.Destroy(ctx, Target{Instance: inst.Name}); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(filepath.Join(main, "revoked.log")); len(log) != 0 {
		t.Fatalf("revoked with another branch's config: %q", log)
	}
}
