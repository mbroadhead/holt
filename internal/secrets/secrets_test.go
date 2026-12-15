package secrets

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

// env gives each test its own home, config and state dirs, and a key.
func env(t *testing.T) (cfgDir, stateDir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HOLT_AGE_KEY", "")
	t.Setenv("MISE_AGE_KEY", "")
	cfgDir, stateDir = filepath.Join(home, "cfg"), filepath.Join(home, "state")
	if _, _, created, err := Keygen(cfgDir); err != nil || !created {
		t.Fatalf("keygen: %v %v", created, err)
	}
	return cfgDir, stateDir
}

func TestKeygenOnceAndPrivate(t *testing.T) {
	cfgDir, _ := env(t)
	fi, err := os.Stat(KeyFile(cfgDir))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	r1, _, created, err := Keygen(cfgDir)
	if err != nil || created || !strings.HasPrefix(r1, "age1") {
		t.Fatalf("second keygen: %q %v %v", r1, created, err)
	}
}

func TestKeptCopyFollowsItsSource(t *testing.T) {
	cfgDir, stateDir := env(t)
	src := filepath.Join(t.TempDir(), "key")
	os.WriteFile(src, []byte("one\n"), 0o600)
	now := time.Now()
	var warned []string
	r := &Resolver{
		Config: Config{Values: map[string]Value{
			"API_KEY": {From: "file:" + src, Keep: "age", MaxAge: "1h"},
		}},
		Group: "shop", StateDir: stateDir, ConfigDir: cfgDir,
		Now:  func() time.Time { return now },
		Warn: func(f string, a ...any) { warned = append(warned, f) },
	}
	ctx := context.Background()
	get := func() string {
		t.Helper()
		m, err := r.Env(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return m["API_KEY"]
	}
	if got := get(); got != "one" {
		t.Fatalf("first: %q", got)
	}
	data, _ := os.ReadFile(PersonalPath(stateDir, "shop"))
	if strings.Contains(string(data), "one") || !strings.Contains(string(data), "BEGIN AGE ENCRYPTED FILE") {
		t.Fatal("the kept copy is not encrypted")
	}

	// Within max_age the copy is used, even when the source changed.
	os.WriteFile(src, []byte("two"), 0o600)
	os.Chtimes(src, now.Add(time.Minute), now.Add(time.Minute))
	if got := get(); got != "one" {
		t.Fatalf("within max_age: %q", got)
	}
	// Past max_age, a new version at the source is fetched.
	now = now.Add(2 * time.Hour)
	if got := get(); got != "two" {
		t.Fatalf("after rotation: %q", got)
	}
	// Source gone: the stale copy, with a warning.
	os.Remove(src)
	now = now.Add(2 * time.Hour)
	if got := get(); got != "two" || len(warned) != 1 {
		t.Fatalf("offline: %q %v", got, warned)
	}
	// A pull wants the source itself: it fails rather than settle for the copy.
	if _, err := r.Pull(ctx, nil); err == nil {
		t.Fatal("pull succeeded with the source gone")
	}
	// A fresh resolver (another process) decrypts the same copy.
	r2 := &Resolver{Config: r.Config, Group: "shop", StateDir: stateDir, ConfigDir: cfgDir}
	if st, err := r2.List(); err != nil || st[0].State != "fresh" || st[0].Version == "" {
		t.Fatalf("%+v %v", st, err)
	}
	// No copy and no source: the error names the reference, never a value.
	r3 := &Resolver{Config: r.Config, Group: "other", StateDir: stateDir, ConfigDir: cfgDir}
	if _, err := r3.Env(ctx); err == nil || !strings.Contains(err.Error(), "API_KEY from file:") {
		t.Fatalf("missing source: %v", err)
	}
}

func TestTeamFileSharedAndRekeyed(t *testing.T) {
	cfgDir, stateDir := env(t)
	me, _, _, _ := Keygen(cfgDir)
	other, _ := age.GenerateX25519Identity()
	team := filepath.Join(t.TempDir(), "shop.secrets.age")
	cfg := Config{
		Recipients: []string{me},
		Backends:   map[string]BackendConfig{"team": {Type: "age", File: team}},
		Values:     map[string]Value{"SMTP_PASSWORD": {From: "team"}},
	}
	r := &Resolver{Config: cfg, Group: "shop", StateDir: stateDir, ConfigDir: cfgDir}
	if err := r.Set("SMTP_PASSWORD", "team", []byte("s3cret")); err != nil {
		t.Fatal(err)
	}
	if m, err := r.Env(context.Background()); err != nil || m["SMTP_PASSWORD"] != "s3cret" {
		t.Fatalf("%v %v", m, err)
	}
	canRead := func(id age.Identity) bool {
		s := &AgeStore{Path: team, Identities: func() ([]age.Identity, error) { return []age.Identity{id}, nil }}
		_, ok, err := s.Entry("SMTP_PASSWORD")
		return err == nil && ok
	}
	if canRead(other) {
		t.Fatal("a non-recipient read the team file")
	}
	cfg.Recipients = append(cfg.Recipients, other.Recipient().String())
	r = &Resolver{Config: cfg, Group: "shop", StateDir: stateDir, ConfigDir: cfgDir}
	if _, err := r.Rekey("team"); err != nil {
		t.Fatal(err)
	}
	if !canRead(other) {
		t.Fatal("rekey did not add the new recipient")
	}
}

func TestPluginAndCLIBackends(t *testing.T) {
	cfgDir, stateDir := env(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	// Stand-ins for gcloud, op and a plugin, printing what the real ones print.
	write := func(name, body string) { os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755) }
	write("gcloud", `case "$3" in
access) echo '{"name":"projects/p/secrets/'"${5#--secret=}"'/versions/7","payload":{"data":"Z2NwLXZhbHVl"}}';;
describe) echo '{"name":"projects/p/secrets/x/versions/7","createTime":"2026-12-01T00:00:00Z"}';;
esac`)
	write("op", `case "$1" in
read) printf 'op-value';;
item) echo '{"version":3,"updated_at":"2026-12-01T00:00:00Z"}';;
esac`)
	write("holt-secret-vault", `read req; case "$req" in *'"op":"get"'*) echo '{"value":"cGx1Z2luLXZhbHVl","version":{"id":"v9"}}';; *) echo '{"error":"no_version"}';; esac`)
	r := &Resolver{
		Config: Config{
			Backends: map[string]BackendConfig{"gcp": {Type: "gcp", Project: "p"}, "v": {Type: "vault"}},
			Values: map[string]Value{
				"A": {From: "gcp:dev-a", Keep: "age"},
				"B": {From: "1password:op://Dev/item/field"},
				"C": {From: "v:path/c", Keep: "age"},
			},
		},
		Group: "shop", StateDir: stateDir, ConfigDir: cfgDir,
	}
	m, err := r.Env(context.Background())
	if err != nil || m["A"] != "gcp-value" || m["B"] != "op-value" || m["C"] != "plugin-value" {
		t.Fatalf("%v %v", m, err)
	}
	st, _ := r.List()
	if st[0].Version != "7" || st[0].Source != "gcp:dev-a" || st[1].State != "on use" || st[2].Version != "v9" {
		t.Fatalf("%+v", st)
	}
}

func TestCheckRefusesMistakes(t *testing.T) {
	for want, c := range map[string]Config{
		"never kept":          {Values: map[string]Value{"X": {From: "gcp:x", Keep: "age", Class: "production"}}},
		"keep must name":      {Values: map[string]Value{"X": {From: "gcp:x", Keep: "gcp"}}},
		"no secrets backend":  {Values: map[string]Value{"X": {From: "nope:x"}}},
		"recipients is empty": {Backends: map[string]BackendConfig{"team": {Type: "age", File: "t.age"}}},
		"from is required":    {Values: map[string]Value{"X": {}}},
		"max_age":             {Values: map[string]Value{"X": {From: "file:x", MaxAge: "soon"}}},
	} {
		if err := c.Check(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

func TestAuditRecordsAccessNeverValues(t *testing.T) {
	cfgDir, stateDir := env(t)
	src := filepath.Join(t.TempDir(), "key")
	os.WriteFile(src, []byte("hunter2"), 0o600)
	r := &Resolver{
		Config: Config{Values: map[string]Value{"API_KEY": {From: "file:" + src, Keep: "age"}, "LOCAL": {Value: "lit"}}},
		Group:  "shop", Instance: "shop-feat", For: "exec rspec",
		StateDir: stateDir, ConfigDir: cfgDir,
	}
	r.Env(context.Background())
	r.Env(context.Background())
	raw, _ := os.ReadFile(AuditPath(stateDir))
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), `"lit"`) {
		t.Fatal("the audit log holds a value")
	}
	got, err := ReadAudit(stateDir, 10)
	if err != nil || len(got) != 4 {
		t.Fatalf("%d entries, %v", len(got), err)
	}
	if e := got[0]; e.Secret != "API_KEY" || e.Served != "source" || e.For != "exec rspec" || e.Instance != "shop-feat" || e.Pid != os.Getpid() {
		t.Fatalf("%+v", e)
	}
	if got[1].Served != "literal" || got[2].Served != "store" {
		t.Fatalf("%+v", got)
	}
	if last, _ := ReadAudit(stateDir, 1); len(last) != 1 || last[0].Secret != "LOCAL" {
		t.Fatalf("%+v", last)
	}
}

// A command source's output is the value, and looks_like refuses one that
// does not match, such as a live key where a sandbox key belongs.
func TestCommandSourceAndLooksLike(t *testing.T) {
	cfg := Config{Values: map[string]Value{
		"SANDBOX": {From: "command:printf test_1", LooksLike: "^test_"},
		"LIVE":    {From: "command:printf live_1", LooksLike: "^test_"},
	}}
	if err := cfg.Check(); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{Config: cfg, Group: "shop", StateDir: t.TempDir(), ConfigDir: t.TempDir()}
	if v, err := r.resolve(context.Background(), "SANDBOX", false); err != nil || string(v) != "test_1" {
		t.Fatalf("sandbox: %q %v", v, err)
	}
	if _, err := r.resolve(context.Background(), "LIVE", false); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("live key: %v", err)
	}
}

// A refused value never replaces the copy kept of a good one.
func TestRefusedValueIsNotKept(t *testing.T) {
	cfgDir, stateDir := env(t)
	src := filepath.Join(t.TempDir(), "key")
	os.WriteFile(src, []byte("test_1"), 0o600)
	r := &Resolver{Config: Config{Values: map[string]Value{"KEY": {From: "file:" + src, Keep: "age", LooksLike: "^test_"}}}, Group: "shop", StateDir: stateDir, ConfigDir: cfgDir}
	if _, err := r.Pull(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(src, []byte("live_1"), 0o600)
	if _, err := r.Pull(context.Background(), nil); err == nil {
		t.Fatal("a live key was pulled")
	}
	if e, _, _ := r.personal().Entry("KEY"); string(e.Value) != "test_1" {
		t.Fatalf("the kept copy is now %q", e.Value)
	}
}

// A team store inside holt's clone of a remote source is never written: set
// and rekey are refused with what to do instead, and a kept copy there is
// skipped, with a warning, rather than failing the value.
func TestStoreInASourceCloneIsNotWritten(t *testing.T) {
	cfgDir, stateDir := env(t)
	t.Setenv("HOLT_STATE_DIR", stateDir)
	os.MkdirAll(stateDir, 0o700) // for the audit log
	me, _, _, _ := Keygen(cfgDir)
	team := filepath.Join(stateDir, "sources", "example.com", "acme", "holt-workspaces", "shop.secrets.age")
	src := filepath.Join(t.TempDir(), "key")
	os.WriteFile(src, []byte("one"), 0o600)
	var warned []string
	r := &Resolver{
		Config: Config{
			Recipients: []string{me},
			Backends:   map[string]BackendConfig{"team": {Type: "age", File: team}},
			Values:     map[string]Value{"SMTP_PASSWORD": {From: "team"}, "API_KEY": {From: "file:" + src, Keep: "team"}},
		},
		Group: "shop", StateDir: stateDir, ConfigDir: cfgDir,
		Warn: func(f string, a ...any) { warned = append(warned, f) },
	}
	if err := r.Set("SMTP_PASSWORD", "team", []byte("s3cret")); err == nil || !strings.Contains(err.Error(), "your own checkout") {
		t.Fatalf("set into the clone: %v", err)
	}
	if _, err := r.Rekey("team"); err == nil || !strings.Contains(err.Error(), "holt's clone") {
		t.Fatalf("rekey in the clone: %v", err)
	}
	if v, err := r.Value(context.Background(), "API_KEY"); err != nil || string(v) != "one" || len(warned) != 1 {
		t.Fatalf("a kept copy in the clone: %q %v %v", v, err, warned)
	}
	if _, err := os.Stat(team); !os.IsNotExist(err) {
		t.Fatalf("the clone was written: %v", err)
	}

	// A store anywhere else is written as before.
	r.Config.Backends["team"] = BackendConfig{Type: "age", File: filepath.Join(t.TempDir(), "shop.secrets.age")}
	if err := r.Set("SMTP_PASSWORD", "team", []byte("s3cret")); err != nil {
		t.Fatal(err)
	}
}

// A member's recipients are for its own team files: merged over a workspace,
// they must not re-encrypt the workspace's file to fewer people.
func TestMergedRecipientsStayWithTheirFile(t *testing.T) {
	cfgDir, stateDir := env(t)
	me, _, _, _ := Keygen(cfgDir)
	other, _ := age.GenerateX25519Identity()
	dir := t.TempDir()
	ws := Config{
		Recipients: []string{me, other.Recipient().String()},
		Backends:   map[string]BackendConfig{"team": {Type: "age", File: "team.age"}},
	}.Absolute(dir)
	member := Config{
		Recipients: []string{me},
		Backends:   map[string]BackendConfig{"mine": {Type: "age", File: "mine.age"}},
		Values:     map[string]Value{"TOKEN": {From: "team"}},
	}.Absolute(t.TempDir())
	r := &Resolver{Config: ws.Merge(member), Group: "shop", StateDir: stateDir, ConfigDir: cfgDir}
	if err := r.Set("TOKEN", "team", []byte("v")); err != nil {
		t.Fatal(err)
	}
	s := &AgeStore{Path: filepath.Join(dir, "team.age"), Identities: func() ([]age.Identity, error) { return []age.Identity{other}, nil }}
	if _, ok, err := s.Entry("TOKEN"); err != nil || !ok {
		t.Fatalf("the workspace's recipient lost the team file to a member's recipients: %v %v", ok, err)
	}
}

// A backend named with no secret of its own, that neither the member holt
// runs as nor the workspace file has, is ambiguous when several members
// have different ones of that name: holt refuses rather than pick.
func TestLayeredBackendLookup(t *testing.T) {
	team := func(file string) map[string]BackendConfig {
		return map[string]BackendConfig{"team": {Type: "age", File: file}}
	}
	c := Config{
		Values: map[string]Value{"A": {From: "team", Layer: "a"}, "W": {From: "team"}},
		Layers: map[string]map[string]BackendConfig{"": nil, "a": team("/a.age"), "b": team("/b.age"), "b2": team("/b.age"), "c": nil},
	}
	if b, _, err := c.backendOf("A", "team"); err != nil || b.File != "/a.age" {
		t.Fatalf("A: %v %v", b, err)
	}
	c.Here = "b"
	if b, _, err := c.backendOf("NEW", "team"); err != nil || b.File != "/b.age" {
		t.Fatalf("NEW as b: %v %v", b, err)
	}
	c.Here = "c"
	if _, _, err := c.backendOf("NEW", "team"); err == nil || !strings.Contains(err.Error(), "members a, b") {
		t.Fatalf("NEW as c: %v", err)
	}
	// The workspace file's value with no backend of its own is ambiguous too.
	if _, _, err := c.backendOf("W", "team"); err == nil {
		t.Fatal("W read one member's team file")
	}
	// One member's alone is unambiguous.
	delete(c.Layers, "a")
	if b, _, err := c.backendOf("NEW", "team"); err != nil || b.File != "/b.age" {
		t.Fatalf("one team: %v %v", b, err)
	}
}
