package orchestrator

import (
	"context"
	"errors"
	agelib "filippo.io/age"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/secrets"
	"github.com/mbroadhead/holt/internal/workspace"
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
	if _, err := SecretEnv(ctx, Target{Dir: main}, "exec sh"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("exec: %v", err)
	}

	// A person approves; then it runs, with no further question.
	var asked []string
	Confirm = func(p string) bool { asked = append(asked, p); return true }
	pending, err := Approve(main, "")
	if err != nil || !slices.Equal(pending, []string{"secret API_TOKEN from file:" + src}) || len(asked) != 1 {
		t.Fatalf("approve: %v %v %v", pending, asked, err)
	}
	Confirm = nil
	if sv, err := SecretEnv(ctx, Target{Dir: main}, "exec sh"); err != nil || sv[0].Value != "tok" {
		t.Fatalf("after approval: %v %v", sv, err)
	}

	// Changing the source is a new grant.
	other := filepath.Join(t.TempDir(), "other")
	os.WriteFile(other, []byte("x"), 0o600)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(strings.Replace(secret, src, other, 1)), 0o644)
	if _, err := SecretEnv(ctx, Target{Dir: main}, "exec sh"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("new source: %v", err)
	}

	// Narrowing passes silently, and re-adding asks again.
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: {}\n"), 0o644)
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatalf("narrowing: %v", err)
	}
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte(secret), 0o644)
	if _, err := SecretEnv(ctx, Target{Dir: main}, "exec sh"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("re-added grant passed without a person: %v", err)
	}
	// A refused prompt refuses.
	Confirm = func(string) bool { return false }
	if _, err := Approve(main, ""); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("declined: %v", err)
	}
}

func TestDroppingNetworkPolicyIsAWidening(t *testing.T) {
	plan := Plan{Group: "shop"}
	if g := Grants(plan); !slices.Equal(g, []string{defaultGrant}) {
		t.Fatal(g)
	}
}

// Snapshotting compose_files volumes needs a person, but holt up does not:
// it neither asks for the snapshot grants nor drops them once approved.
func TestSnapshotVolumesNeedAPerson(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	plan := Plan{Group: "shop", Volumes: []string{"db_data", "uploads"}}
	Confirm = nil
	t.Cleanup(func() { Confirm = nil })

	if err := approve(plan, false); err != nil {
		t.Fatalf("holt up asked for snapshot grants: %v", err)
	}
	if err := approve(plan, true); !errors.Is(err, ErrNotApproved) || !strings.Contains(err.Error(), "snapshot volume db_data") {
		t.Fatalf("snapshot without a person: %v", err)
	}

	Confirm = func(string) bool { return true }
	if err := approve(plan, true); err != nil {
		t.Fatal(err)
	}
	Confirm = nil
	if err := approve(plan, false); err != nil {
		t.Fatal(err)
	}
	if err := approve(plan, true); err != nil {
		t.Fatalf("holt up dropped the approved snapshot grants: %v", err)
	}

	// A volume leaving the config drops its grant; coming back asks again.
	approve(Plan{Group: "shop", Volumes: []string{"uploads"}}, false)
	if err := approve(plan, true); !errors.Is(err, ErrNotApproved) || !strings.Contains(err.Error(), "snapshot volume db_data") ||
		strings.Contains(err.Error(), "uploads") {
		t.Fatalf("re-added volume: %v", err)
	}
}

// Intercepting a host mints a certificate for it that this machine trusts,
// so a new intercepted host needs a person; its target container does not.
func TestInterceptNeedsAPerson(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	Confirm = nil
	t.Cleanup(func() { Confirm = nil })
	plan := func(hosts ...string) Plan {
		nw := &driver.Network{Egress: map[string]driver.Egress{}, Links: [][2]string{}}
		for _, h := range hosts {
			nw.Intercept = append(nw.Intercept, driver.Intercept{Host: h, To: "api", Port: 8080})
		}
		return Plan{Group: "shop", Network: nw}
	}
	approve(plan(), false) // no grants: recorded silently

	if err := approve(plan("api.payments.example"), false); !errors.Is(err, ErrNotApproved) || !strings.Contains(err.Error(), "intercept api.payments.example") {
		t.Fatalf("intercept without a person: %v", err)
	}
	Confirm = func(string) bool { return true }
	if err := approve(plan("api.payments.example"), false); err != nil {
		t.Fatal(err)
	}
	Confirm = nil
	moved := plan("api.payments.example")
	moved.Network.Intercept[0].To, moved.Network.Intercept[0].Port = "mock", 9000
	if err := approve(moved, false); err != nil {
		t.Fatalf("a new target for an approved host asked again: %v", err)
	}
	if err := approve(plan("api.payments.example", "accounts.example"), false); !errors.Is(err, ErrNotApproved) || !strings.Contains(err.Error(), "intercept accounts.example") {
		t.Fatalf("a second host without a person: %v", err)
	}
}

// A remote workspace's commands are grants, and the prompt names the source
// commits since a person last approved, not since the last silent record.
func TestRemoteSourceApproval(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	src := &config.Source{Git: "git@example.com:acme/holt.git"}
	plan := func(commit string, trust ...string) Plan {
		return Plan{Group: "shop", Workspace: &workspace.Workspace{Source: src, Commit: commit, Trust: trust}}
	}
	var asked []string
	Confirm = func(p string) bool { asked = append(asked, p); return true }
	defer func() { Confirm = nil }()
	if err := approve(plan("aaaa", "bootstrap seed runs make seed"), false); err != nil || len(asked) != 1 {
		t.Fatalf("first use: %v %q", err, asked)
	}
	if err := approve(plan("bbbb", "bootstrap seed runs make seed"), false); err != nil || len(asked) != 1 {
		t.Fatalf("a pull that changes nothing granted asked: %v %q", err, asked)
	}
	if err := approve(plan("cccc", "bootstrap seed runs make seed --all"), false); err != nil || len(asked) != 2 ||
		!strings.Contains(asked[1], "make seed --all") || !strings.Contains(asked[1], "diff aaaa cccc") {
		t.Fatalf("changed command: %v %q", err, asked)
	}
	Confirm = nil
	if err := approve(plan("dddd", "bootstrap seed runs rm -rf ~"), false); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("no person: %v", err)
	}
}

func TestUnboundCredentialRefusesUp(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	plan := Plan{Group: "shop", Workspace: &workspace.Workspace{Unbound: []string{"billing sandbox BILLING_API_KEY"}}}
	if err := approve(plan, false); !errors.Is(err, workspace.ErrUnbound) || !strings.Contains(err.Error(), "holt integrations discover") {
		t.Fatalf("unbound: %v", err)
	}
	// A member's holt.local.yml supplying it binds it; the integration's
	// looks_like still holds for that value.
	plan.Secrets = secrets.Config{Values: map[string]secrets.Value{"BILLING_API_KEY": {Value: "live_1"}}}
	plan.Workspace.LooksLike = map[string]string{"BILLING_API_KEY": "^test_"}
	if err := approve(plan, false); errors.Is(err, workspace.ErrUnbound) {
		t.Fatalf("supplied by a member, still unbound: %v", err)
	}
	if _, err := plan.Resolver().Env(context.Background()); err == nil || !strings.Contains(err.Error(), "does not look like") {
		t.Fatalf("a live key passed the integration's looks_like: %v", err)
	}
	// A layer's own looks_like is checked as well, never instead.
	plan.Secrets.Values["BILLING_API_KEY"] = secrets.Value{Value: "live_1", LooksLike: ".*"}
	if _, err := plan.Resolver().Env(context.Background()); err == nil || !strings.Contains(err.Error(), "does not look like ^test_") {
		t.Fatalf("a member's looks_like switched off the integration's: %v", err)
	}
}

// Where a secret's copy is written, a backend's settings, and a team file's
// recipients are all grants: changing any asks a person again.
func TestSecretGrantsCoverKeepBackendsAndRecipients(t *testing.T) {
	base := func() secrets.Config {
		return secrets.Config{
			Recipients: []string{"age1a"},
			Backends:   map[string]secrets.BackendConfig{"vault": {Type: "gcp", Project: "staging"}, "team": {Type: "age", File: "/t.age"}},
			Values:     map[string]secrets.Value{"KEY": {From: "vault:stripe", Keep: "team"}},
		}
	}
	before := Grants(Plan{Group: "shop", Secrets: base()})
	for what, change := range map[string]func(*secrets.Config){
		"project":   func(c *secrets.Config) { c.Backends["vault"] = secrets.BackendConfig{Type: "gcp", Project: "prod"} },
		"keep":      func(c *secrets.Config) { c.Values["KEY"] = secrets.Value{From: "vault:stripe", Keep: "age"} },
		"recipient": func(c *secrets.Config) { c.Recipients = append(c.Recipients, "age1b") },
		"file":      func(c *secrets.Config) { c.Backends["team"] = secrets.BackendConfig{Type: "age", File: "/leak.age"} },
	} {
		c := base()
		change(&c)
		if slices.Equal(Grants(Plan{Group: "shop", Secrets: c}), before) {
			t.Errorf("changing the %s asked nothing", what)
		}
	}
}

// holt secret pull reaches sources only once a person approved them: a
// command: source is shell from holt.yml.
func TestPlanApproveGatesSecretSources(t *testing.T) {
	main, _ := setup(t)
	Confirm = nil // an agent's shell: nobody to ask
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("secrets:\n  values:\n    X: { from: \"command:touch pwned\", keep: age }\n"), 0o644)
	plan, err := Resolve(main)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Approve(); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("unapproved command source: %v", err)
	}
}

// A team file in the checkout grants the same from every worktree of the
// repo, a workspace member's too, whichever checkout holt up ran in.
func TestTeamFileGrantSameInEveryWorktree(t *testing.T) {
	plan := func(entry, member string) Plan {
		return Plan{Group: "shop", ID: gitwt.Identity{Root: entry}, Secrets: secrets.Config{
			Recipients: []string{"age1a"},
			Backends:   map[string]secrets.BackendConfig{"team": {Type: "age", File: "secrets.age"}},
			Values:     map[string]secrets.Value{"KEY": {From: "team:KEY"}},
		}.InCheckout(member)}
	}
	if a, b := Grants(plan("/src/a", "/src/a")), Grants(plan("/src/b", "/src/b")); !slices.Equal(a, b) {
		t.Fatalf("%q\n%q", a, b)
	}
	if a, b := Grants(plan("/src/web", "/src/api")), Grants(plan("/src/web", "/wt/api-feature")); !slices.Equal(a, b) {
		t.Fatalf("a member's team file: %q\n%q", a, b)
	}
}

// Two members' team files of one relative path are two grants: another member
// declaring the backend, and winning the merge, asks again.
func TestTeamFileGrantNamesItsMember(t *testing.T) {
	web, api := shop(t)
	id, _ := agelib.GenerateX25519Identity()
	team := "secrets:\n  recipients: [" + id.Recipient().String() + "]\n  backends:\n    team: { type: age, file: secrets.age }\n"
	os.WriteFile(filepath.Join(api, "holt.yml"), []byte(team+"  values:\n    KEY: { from: \"team:KEY\" }\n"), 0o644)
	grants := func() []string {
		plan, err := Resolve(api)
		if err != nil {
			t.Fatal(err)
		}
		return Grants(plan)
	}
	before := grants()
	if !slices.ContainsFunc(before, func(g string) bool { return strings.Contains(g, "file secrets.age of member api") }) {
		t.Fatalf("api's team file grant does not name api: %q", before)
	}
	// web's own team file, of the same backend name and path, is web's:
	// api's KEY still reads api's, so nothing new is granted.
	os.WriteFile(filepath.Join(web, "holt.yml"), []byte(team), 0o644)
	if after := grants(); !slices.Equal(before, after) {
		t.Fatalf("web's team file took api's secret: %q, was %q", after, before)
	}
}

// Two members' team files of one backend name each serve their own
// member's secrets, rather than the last member's serving both.
func TestEachMembersSecretsReadItsOwnTeamFile(t *testing.T) {
	web, api := shop(t)
	t.Setenv("HOME", t.TempDir())
	recipient, _, _, err := secrets.Keygen(config.Dir())
	if err != nil {
		t.Fatal(err)
	}
	team := "secrets:\n  recipients: [" + recipient + "]\n  backends:\n    team: { type: age, file: secrets.age }\n"
	os.WriteFile(filepath.Join(api, "holt.yml"), []byte(team+"  values:\n    API_KEY: { from: team }\n"), 0o644)
	os.WriteFile(filepath.Join(web, "holt.yml"), []byte(team+"  values:\n    WEB_KEY: { from: team }\n"), 0o644)
	plan, err := Resolve(api)
	if err != nil {
		t.Fatal(err)
	}
	r := plan.Resolver()
	for name, val := range map[string]string{"API_KEY": "api-value", "WEB_KEY": "web-value"} {
		if err := r.Set(name, "team", []byte(val)); err != nil {
			t.Fatal(err)
		}
	}
	for dir, name := range map[string]string{api: "API_KEY", web: "WEB_KEY"} {
		if _, err := os.Stat(filepath.Join(dir, "secrets.age")); err != nil {
			t.Fatalf("%s went elsewhere: %v", name, err)
		}
	}
	for name, want := range map[string]string{"API_KEY": "api-value", "WEB_KEY": "web-value"} {
		got, err := plan.Resolver().Value(context.Background(), name)
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
	// A store named with no secret of its own is the member's that holt
	// runs as: rekey, and set of a name nobody defines yet.
	for dir, member := range map[string]string{api: "api", web: "web"} {
		p, err := Resolve(dir)
		if err != nil {
			t.Fatal(err)
		}
		r, err := p.ResolverAs("")
		if err != nil {
			t.Fatal(err)
		}
		if path, err := r.Rekey("team"); err != nil || path != filepath.Join(dir, "secrets.age") {
			t.Fatalf("rekey team in %s's checkout: %s %v", member, path, err)
		}
		if path, err := r.StorePath("NEW_KEY", "team"); err != nil || path != filepath.Join(dir, "secrets.age") {
			t.Fatalf("set NEW_KEY in %s's checkout goes to %s %v", member, path, err)
		}
	}
	other, err := plan.ResolverAs("web") // plan is api's checkout's
	if err != nil {
		t.Fatal(err)
	}
	if path, err := other.Rekey("team"); err != nil || path != filepath.Join(web, "secrets.age") {
		t.Fatalf("rekey team --member web: %s %v", path, err)
	}
	if _, err := plan.ResolverAs("nobody"); err == nil || !strings.Contains(err.Error(), "no member \"nobody\"") {
		t.Fatalf("--member nobody: %v", err)
	}
	// Alike in text, they read different files: two definitions, refused.
	os.WriteFile(filepath.Join(web, "holt.yml"), []byte(team+"  values:\n    API_KEY: { from: team }\n"), 0o644)
	if _, err := Resolve(api); err == nil || !strings.Contains(err.Error(), "both define secret API_KEY") {
		t.Fatalf("got %v", err)
	}
}

// A before_destroy hook whose secrets wait for a person stops destroy before
// any data goes; a before_down hook in the same state is skipped.
func TestDestroyHookWaitingForApprovalKeepsData(t *testing.T) {
	main, _ := setup(t)
	f := &fakeDriver{ups: map[string][]string{}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	Confirm = nil
	src := filepath.Join(t.TempDir(), "token")
	os.WriteFile(src, []byte("tok"), 0o600)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services:\n  postgres: {}\nhooks:\n  before_down: [\"echo down >> down.log\"]\n  before_destroy: [\"echo backup >> backup.log\"]\nsecrets:\n  values:\n    API_TOKEN: { from: \"file:"+src+"\" }\n"), 0o644)
	if _, err := o.Down(ctx, Target{Dir: main}); err != nil {
		t.Fatalf("down: %v", err)
	}
	if _, err := o.Destroy(ctx, Target{Dir: main}); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("destroy: %v", err)
	}
	if len(f.destroyed) != 0 {
		t.Fatalf("data destroyed without the hook: %v", f.destroyed)
	}
}

// exec, start and hooks reach approval through SecretVars: a config with no
// secrets that widened its network is refused there too.
func TestWideningWithNoSecretsRefusesSecretVars(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	Confirm = nil
	t.Cleanup(func() { Confirm = nil })
	nw := &driver.Network{Egress: map[string]driver.Egress{}, Links: [][2]string{}}
	plan := Plan{Group: "shop", Network: nw}
	if sv, err := plan.SecretVars(context.Background(), "exec sh", nil); err != nil || sv != nil {
		t.Fatalf("no grants: %v %v", sv, err)
	}
	nw.Intercept = []driver.Intercept{{Host: "api.payments.example", To: "api", Port: 8080}}
	if _, err := plan.SecretVars(context.Background(), "exec sh", nil); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("widened, no secrets: %v", err)
	}
}
