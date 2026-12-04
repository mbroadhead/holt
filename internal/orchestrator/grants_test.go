package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWideningNeedsAPerson(t *testing.T) {
	main, _ := setup(t)
	Confirm = nil // an agent's shell: nobody to ask
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "token")
	os.WriteFile(src, []byte("tok"), 0o600)

	// Plain project: its default open egress needs nobody.
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatalf("plain project: %v", err)
	}

	// Naming a secret widens; refused without a person, also at exec time.
	secret := "services:\n  postgres: {}\nsecrets:\n  values:\n    API_TOKEN: { from: \"file:" + src + "\" }\n"
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(secret), 0o644)
	if _, _, err := o.Up(ctx, main); !errors.Is(err, ErrNotApproved) || !strings.Contains(err.Error(), "secret API_TOKEN from file:") {
		t.Fatalf("up: %v", err)
	}
	if _, err := SecretEnv(ctx, main, "exec sh"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("exec: %v", err)
	}

	// A person approves; then it runs, with no further question.
	var asked []string
	Confirm = func(p string) bool { asked = append(asked, p); return true }
	pending, err := Approve(main)
	if err != nil || !slices.Equal(pending, []string{"secret API_TOKEN from file:" + src}) || len(asked) != 1 {
		t.Fatalf("approve: %v %v %v", pending, asked, err)
	}
	Confirm = nil
	if sv, err := SecretEnv(ctx, main, "exec sh"); err != nil || sv[0].Value != "tok" {
		t.Fatalf("after approval: %v %v", sv, err)
	}

	// Changing the source is a new grant.
	other := filepath.Join(t.TempDir(), "other")
	os.WriteFile(other, []byte("x"), 0o600)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(strings.Replace(secret, src, other, 1)), 0o644)
	if _, err := SecretEnv(ctx, main, "exec sh"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("new source: %v", err)
	}

	// Narrowing passes silently, and re-adding asks again.
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: {}\n"), 0o644)
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatalf("narrowing: %v", err)
	}
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(secret), 0o644)
	if _, err := SecretEnv(ctx, main, "exec sh"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("re-added grant passed without a person: %v", err)
	}
	// A refused prompt refuses.
	Confirm = func(string) bool { return false }
	if _, err := Approve(main); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("declined: %v", err)
	}
}

func TestDroppingNetworkPolicyIsAWidening(t *testing.T) {
	plan := Plan{Group: "shop"}
	if g := Grants(plan); !slices.Equal(g, []string{defaultGrant}) {
		t.Fatal(g)
	}
}
