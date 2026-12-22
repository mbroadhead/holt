package orchestrator

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

// repo makes a git repo with one commit at dir.
func repo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	git(t, dir, "init", "-q", "-b", "main")
	for name, body := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "init")
}

func shop(t *testing.T) (web, api string) {
	t.Helper()
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", cfg)
	Confirm = func(string) bool { return true }
	t.Cleanup(func() { Confirm = nil })
	base, _ := filepath.EvalSymlinks(t.TempDir())
	web, api = filepath.Join(base, "shop-web"), filepath.Join(base, "shop-api")
	repo(t, web, map[string]string{"README": "web"})
	repo(t, api, map[string]string{"docker/Dockerfile": "FROM scratch\n"})
	os.MkdirAll(filepath.Join(cfg, "workspaces"), 0o755)
	os.WriteFile(filepath.Join(cfg, "workspaces", "shop.yml"), []byte(fmt.Sprintf(`name: shop
members:
  web:
    path: %s
    env:
      API_URL: "{{ .Members.api.URL }}"
  api:
    path: %s
    compose:
      build: docker
      port: 80
      env:
        DB: "{{ .Services.postgres.Internal }}"
        WEB: "{{ .Members.web.Internal }}"
services:
  postgres: {}
bootstrap:
  - name: seed
    in: api
    run: echo seeded >> seeded.log
    once: true
  - name: marker
    run: touch marker
    done_when: test -f marker
`, web, api)), 0o644)
	return web, api
}

func envMap(t *testing.T, dir string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ".holt", "env"))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		m[k] = v
	}
	return m
}

func TestWorkspaceInstance(t *testing.T) {
	web, api := shop(t)
	f := &fakeDriver{ups: map[string][]string{}}
	rt := &fakeRouter{routes: map[string]router.Route{}}
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()

	inst, _, err := o.Up(ctx, web)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Name != "shop" || inst.Workspace != "shop" || inst.Member != "web" {
		t.Fatalf("instance %+v", inst)
	}
	p := inst.Ports
	if p["web"] == 0 || p["api"] == 0 || p["postgres"] == 0 || p["web"] == p["api"] || p["api"] == p["postgres"] {
		t.Fatalf("ports %v", p)
	}
	env := envMap(t, web)
	want := map[string]string{
		"HOLT_WORKSPACE": "shop", "HOLT_MEMBER": "web", "HOLT_HOST": "web.shop.localhost",
		"PORT":    fmt.Sprint(p["web"]),
		"API_URL": fmt.Sprintf("http://127.0.0.1:%d", p["api"]),
		"PGPORT":  fmt.Sprint(p["postgres"]),
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s=%q, want %q", k, env[k], v)
		}
	}
	if len(f.apps) != 1 || f.apps[0].Name != "api" || f.apps[0].Context != filepath.Join(api, "docker") ||
		f.apps[0].Env["DB"] != "postgres:5432" || f.apps[0].Env["WEB"] != fmt.Sprintf("host.docker.internal:%d", p["web"]) {
		t.Fatalf("apps %+v", f.apps)
	}
	if rt.routes["holt-shop-web"].Host != "web.shop.localhost" || rt.routes["holt-shop-api"].Host != "api.shop.localhost" {
		t.Fatalf("routes %+v", rt.routes)
	}

	// Bootstrap: once runs one time, done_when skips.
	if _, _, err := o.Up(ctx, web); err != nil {
		t.Fatal(err)
	}
	if log, _ := os.ReadFile(filepath.Join(api, "seeded.log")); string(log) != "seeded\n" {
		t.Fatalf("seed log %q", log)
	}
	if _, err := os.Stat(filepath.Join(web, "marker")); err != nil {
		t.Fatal("marker step did not run in the checkout")
	}

	// Another member's env, from this instance.
	_, vars, err := Env(Target{Dir: web, Member: "api"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range vars {
		got[v.Key] = v.Value
	}
	if got["PORT"] != fmt.Sprint(p["api"]) || got["HOLT_HOST"] != "api.shop.localhost" || got["HOLT_MEMBER"] != "api" {
		t.Fatalf("api env %v", got)
	}
	if dir, err := Dir(Target{Dir: web, Member: "api"}); err != nil || dir != api {
		t.Fatalf("api dir %s %v", dir, err)
	}

	// A worktree of web is its own instance; api follows the branch when it has one.
	wt := web + "-feat"
	git(t, web, "worktree", "add", "-q", "-b", "feat", wt)
	apiWt := api + "-feat"
	git(t, api, "worktree", "add", "-q", "-b", "feat", apiWt)
	feat, _, err := o.Up(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if feat.Name != "shop-feat" || feat.Members["api"].Checkout != apiWt || feat.Hosts["web"] != "web.feat.shop.localhost" {
		t.Fatalf("feat %+v", feat)
	}
	for k, v := range feat.Ports {
		for k2, v2 := range p {
			if v == v2 {
				t.Fatalf("feat %s shares port %d with main %s", k, v, k2)
			}
		}
	}
	if log, _ := os.ReadFile(filepath.Join(apiWt, "seeded.log")); string(log) != "seeded\n" {
		t.Fatalf("feat seed log %q", log)
	}

	if _, err := o.Down(ctx, Target{Dir: wt}); err != nil {
		t.Fatal(err)
	}
	if _, ok := rt.routes["holt-shop-feat-api"]; ok {
		t.Fatal("down left the api route")
	}
	reg, _ := registry.Read()
	if len(reg.Instances) != 2 {
		t.Fatalf("instances %v", reg.Instances)
	}
}

func TestRepoInTwoWorkspaces(t *testing.T) {
	web, _ := shop(t)
	cfg := os.Getenv("HOLT_CONFIG_DIR")
	os.WriteFile(filepath.Join(cfg, "workspaces", "other.yml"),
		[]byte(fmt.Sprintf("name: other\nmembers:\n  site:\n    path: %s\n", web)), 0o644)
	if _, err := Resolve(web); err == nil || !strings.Contains(err.Error(), "several workspaces") {
		t.Fatalf("got %v", err)
	}
	os.WriteFile(filepath.Join(web, "holt.local.yml"), []byte("workspace: other\n"), 0o644)
	plan, err := Resolve(web)
	if err != nil || plan.Workspace.Name != "other" || plan.Member != "site" {
		t.Fatalf("plan %+v %v", plan.Workspace, err)
	}
	os.WriteFile(filepath.Join(web, "holt.local.yml"), []byte("workspace: none\n"), 0o644)
	if plan, err := Resolve(web); err != nil || plan.Workspace != nil {
		t.Fatalf("none: %+v %v", plan.Workspace, err)
	}
}

func TestWorkspaceFileErrors(t *testing.T) {
	web, _ := shop(t)
	cfg := os.Getenv("HOLT_CONFIG_DIR")
	for body, want := range map[string]string{
		"name: wrong\nmembers:\n  a: { path: /tmp }\n":                                     "must be \"bad\"",
		"name: bad\nmembers:\n  a: { path: /tmp }\nservices:\n  a: {}\n":                   "both a member and a service",
		"name: bad\nmembers:\n  a: { path: /tmp, compose: { build: . } }\n":                "compose.port is required",
		"name: bad\nmembers:\n  a: { path: /tmp }\nbootstrap:\n  - name: x\n":              "name and run are required",
		"name: bad\nmembers:\n  a: { path: /tmp, colour: red }\n":                          "colour",
		"name: bad\nmembers:\n  a: { path: /tmp }\ndatasets:\n  d: { url: x, run: cat }\n": "sha256 is required",
		"name: bad\nmembers:\n  a: { path: /tmp }\ndatasets:\n  d: { url: x, run: cat, sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, key: K }\n":                                                    "key K is not in secrets.values",
		"name: bad\nmembers:\n  a: { path: /tmp }\nbootstrap:\n  - { name: s, run: x, after: nope }\n":                                                                                                                          "after names no dataset",
		"name: bad\nmembers:\n  a: { path: /tmp }\ndatasets:\n  d: { url: x, run: cat, sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa }\nbootstrap:\n  - { name: s, run: x, after: d, once: true }\n": "drop once",
	} {
		os.WriteFile(filepath.Join(cfg, "workspaces", "bad.yml"), []byte(body), 0o644)
		if _, err := Resolve(web); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", body, err, want)
		}
	}
}

// A workspace file brings the compose files, so the member's repo has none:
// they read the member's checkout from HOLT_CHECKOUT_<MEMBER>, which follows
// the instance's binding, and the member's web_port is set in the workspace.
func TestWorkspaceComposeFiles(t *testing.T) {
	web, api := shop(t)
	wsDir := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces")
	envDir := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "shop-env")
	os.MkdirAll(envDir, 0o755)
	compose := filepath.Join(envDir, "compose.yml")
	writeCompose := func(mount string) {
		os.WriteFile(compose, []byte("services:\n  app:\n    image: nginx\n    volumes: [\""+mount+":/app\"]\n"), 0o644)
	}
	writeCompose("${HOLT_CHECKOUT_WEB}")
	os.WriteFile(filepath.Join(wsDir, "shop.yml"), []byte(fmt.Sprintf(`name: shop
members:
  web: { path: %s, web_port: app }
  api: { path: %s, compose: { build: docker, port: 80 } }
compose_files: [../shop-env/compose.yml]
`, web, api)), 0o644)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"app": {80}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	inst, _, err := o.Up(ctx, web)
	if err != nil {
		t.Fatal(err)
	}
	real := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r } // the temp dir is under a symlink on macOS
	if len(f.files) != 1 || len(f.files[0]) != 1 || f.files[0][0] != real(compose) {
		t.Fatalf("file sets %v", f.files)
	}
	if f.env["HOLT_CHECKOUT_WEB"] != web || f.env["HOLT_CHECKOUT_API"] != api || real(f.env["HOLT_WORKSPACE_DIR"]) != real(wsDir) {
		t.Fatalf("env %v", f.env)
	}
	if inst.Ports["web"] == 0 || inst.Ports["web"] != inst.Ports["app"] {
		t.Fatalf("web does not go to app: %v", inst.Ports)
	}

	// A worktree's instance reads the worktree's checkout.
	wt := web + "-feat"
	git(t, web, "worktree", "add", "-q", "-b", "feat", wt)
	if _, _, err := o.Up(ctx, wt); err != nil {
		t.Fatal(err)
	}
	if f.env["HOLT_CHECKOUT_WEB"] != wt {
		t.Fatalf("worktree env %v", f.env)
	}

	writeCompose("${HOLT_CHECKOUT_NOPE}")
	if _, _, err := o.Up(ctx, web); err == nil || !strings.Contains(err.Error(), "HOLT_CHECKOUT_NOPE") {
		t.Fatalf("unknown member: %v", err)
	}
}

// A member that runs its own compose stack: web_port routes its host name and
// PORT to that compose port, as it does for a single checkout.
func TestWorkspaceMemberWebPort(t *testing.T) {
	web, _ := shop(t)
	os.WriteFile(filepath.Join(web, "compose.yml"), []byte("services:\n  app: { image: nginx }\n"), 0o644)
	os.WriteFile(filepath.Join(web, "holt.yml"), []byte("compose_files: [compose.yml]\nweb_port: app\n"), 0o644)
	f := &fakeDriver{ups: map[string][]string{}, published: map[string][]int{"app": {80}}}
	o := Orchestrator{Driver: f}
	ctx := context.Background()
	inst, _, err := o.Up(ctx, web)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Ports["web"] == 0 || inst.Ports["web"] != inst.Ports["app"] {
		t.Fatalf("member web does not go to app: %v", inst.Ports)
	}
	if env := envMap(t, web); env["PORT"] != fmt.Sprint(inst.Ports["app"]) {
		t.Fatalf("PORT %s, app %d", env["PORT"], inst.Ports["app"])
	}
	again, _, err := o.Up(ctx, web)
	if err != nil || again.Ports["web"] != inst.Ports["web"] {
		t.Fatalf("port moved on a second up: %v %v", again.Ports, err)
	}
	if rs := router.InstanceRoutes(again); again.Subdomains["web"] || rs[0].Subdomains || rs[len(rs)-1].Subdomains {
		t.Fatalf("subdomains routed without web_subdomains: %+v", rs)
	}
	os.WriteFile(filepath.Join(web, "holt.yml"), []byte("compose_files: [compose.yml]\nweb_port: app\nweb_subdomains: true\n"), 0o644)
	sub, _, err := o.Up(ctx, web)
	if err != nil || !sub.Subdomains["web"] {
		t.Fatalf("web_subdomains: %v %v", sub.Subdomains, err)
	}
	for _, rt := range router.InstanceRoutes(sub) {
		if rt.Subdomains != (rt.Host == sub.Hosts["web"]) {
			t.Fatalf("only member web's route takes subdomains: %+v", rt)
		}
	}

	os.WriteFile(filepath.Join(web, "holt.yml"), []byte("compose_files: [compose.yml]\nweb_port: nope\n"), 0o644)
	if _, _, err := o.Up(ctx, web); err == nil || !strings.Contains(err.Error(), "member web: web_port nope") {
		t.Fatalf("unknown web_port: %v", err)
	}
	os.WriteFile(filepath.Join(web, "holt.yml"), []byte("compose_files: [compose.yml]\nweb_port: app\nprocesses:\n  web: { cmd: x }\n"), 0o644)
	if _, err := Resolve(web); err == nil || !strings.Contains(err.Error(), "PORT") {
		t.Fatalf("web_port with processes: %v", err)
	}
}

func TestWorkspaceNetworkPolicy(t *testing.T) {
	web, _ := shop(t)
	file := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "shop.yml")
	base, _ := os.ReadFile(file)
	write := func(network string) {
		os.WriteFile(file, append(append([]byte{}, base...), []byte(network)...), 0o644)
	}
	write("network:\n  egress:\n    web: { allow: [rubygems.org] }\n    api: open\n  links:\n    - api -> postgres\n")
	f := &fakeDriver{ups: map[string][]string{}}
	o := Orchestrator{Driver: f}
	inst, _, err := o.Up(context.Background(), web)
	if err != nil {
		t.Fatal(err)
	}
	nw := f.network
	if nw == nil || nw.Egress["postgres"].Mode != "deny" || nw.Egress["api"].Mode != "open" || !nw.Host["web"] || nw.Host["api"] ||
		len(nw.Links) != 1 || nw.Links[0] != [2]string{"api", "postgres"} {
		t.Fatalf("network %+v", nw)
	}
	proxy := inst.Ports["proxy-web"]
	if proxy == 0 {
		t.Fatalf("no proxy port: %v", inst.Ports)
	}
	if env := envMap(t, web); env["HTTPS_PROXY"] != fmt.Sprintf("http://127.0.0.1:%d", proxy) {
		t.Fatalf("env %v", env)
	}
	if !strings.Contains(inst.Policy["web"], "advisory") || !strings.Contains(inst.Policy["api"], "enforced") {
		t.Fatalf("policy %v", inst.Policy)
	}

	for network, want := range map[string]string{
		"network:\n  links: [web -> postgres]\n":                "runs on the host",
		"network:\n  egress:\n    api: { allow: [bad_host] }\n": "not a domain",
		"network:\n  egress:\n    nope: open\n":                 "no member or service",
		"network:\n  egress:\n    api: sometimes\n":             "use deny, open",
		"network:\n  links: [api to postgres]\n":                "a -> b",
	} {
		write(network)
		if _, err := Resolve(web); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", network, err, want)
		}
	}
}

func TestAnotherMembersCheckoutFindsTheInstance(t *testing.T) {
	web, api := shop(t)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}, Router: &fakeRouter{routes: map[string]router.Route{}}}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, web); err != nil {
		t.Fatal(err)
	}
	inst, err := Find(Target{Dir: filepath.Join(api, "docker")})
	if err != nil || inst.Name != "shop" {
		t.Fatalf("from api: %v %v", inst, err)
	}
	// It acts as api, not as the checkout holt up ran in.
	_, vars, err := Env(Target{Dir: api})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vars {
		if v.Key == "HOLT_MEMBER" && v.Value != "api" {
			t.Fatalf("HOLT_MEMBER=%s", v.Value)
		}
	}
	if dir, err := Dir(Target{Dir: api}); err != nil || dir != api {
		t.Fatalf("dir %q %v", dir, err)
	}
	if dir, err := Dir(Target{Dir: api, Member: "web"}); err != nil || dir != web {
		t.Fatalf("--member web: %q %v", dir, err)
	}
	// status and open read the port and host of the member they act as.
	for dir, want := range map[string]string{web: "web", api: "api"} {
		as, err := FindAs(Target{Dir: dir})
		if err != nil || as.Self() != want || as.Ports[as.Self()] != inst.Ports[want] || router.Host(as) != want+".shop.localhost" {
			t.Fatalf("FindAs from %s: %+v %v", want, as, err)
		}
	}
	if as, err := FindAs(Target{Dir: api, Member: "web"}); err != nil || as.Self() != "web" {
		t.Fatalf("FindAs --member web: %v %v", as, err)
	}
	if again, _ := Find(Target{Dir: api}); again.Member != "web" {
		t.Fatalf("FindAs changed the registry's instance: member %s", again.Member)
	}

	// Worktrees of web on a branch borrow api's main checkout: the main instance wins.
	base := filepath.Dir(web)
	for _, b := range []string{"feat-a", "feat-b"} {
		wt := filepath.Join(base, "shop-web-"+b)
		git(t, web, "worktree", "add", "-q", "-b", b, wt)
		if _, _, err := o.Up(ctx, wt); err != nil {
			t.Fatal(err)
		}
	}
	if inst, err := Find(Target{Dir: api}); err != nil || inst.Name != "shop" {
		t.Fatalf("with worktrees: %v %v", inst, err)
	}
	// Without it, two instances claim api: the user picks.
	if _, err := o.Destroy(ctx, Target{Dir: web}); err != nil {
		t.Fatal(err)
	}
	if _, err := Find(Target{Dir: api}); err == nil || !strings.Contains(err.Error(), "shop-feat-a, shop-feat-b: pass --instance") {
		t.Fatalf("ambiguous: %v", err)
	}
}

func TestWorkspaceInterceptAndCapture(t *testing.T) {
	web, _ := shop(t)
	file := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "shop.yml")
	base, _ := os.ReadFile(file)
	write := func(network string) {
		os.WriteFile(file, append(append([]byte{}, base...), []byte(network)...), 0o644)
	}
	f := &fakeDriver{ups: map[string][]string{}}
	o := Orchestrator{Driver: f}
	Confirm = func(string) bool { return true } // a person approves capture's forwarding
	t.Cleanup(func() { Confirm = nil })

	// --capture on a workspace with no network section: this run only, and
	// the approval stays what the config grants.
	if _, _, err := o.UpWith(context.Background(), web, UpOptions{Capture: true}); err != nil {
		t.Fatal(err)
	}
	if f.network == nil || f.network.Capture == nil || len(f.network.Capture.Forward) != 0 {
		t.Fatalf("--capture network %+v", f.network)
	}
	plan, err := Resolve(web)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := readApproval(plan.Group); a != nil && slices.ContainsFunc(a.Grants, func(g string) bool { return strings.HasPrefix(g, "capture") }) {
		t.Fatalf("--capture recorded %v", a.Grants)
	}

	write("network:\n  intercept:\n    api.payments.example: api:8080\n    api.tax.example: { to: postgres:5432, http: true }\n" +
		"  ca_bundle: { postgres: false }\n  capture: { forward: [example.com] }\n")
	inst, _, err := o.Up(context.Background(), web)
	if err != nil {
		t.Fatal(err)
	}
	nw := f.network
	if len(nw.Intercept) != 2 || nw.Intercept[0] != (driver.Intercept{Host: "api.payments.example", To: "api", Port: 8080}) ||
		!nw.Intercept[1].HTTP || !nw.NoCABundle["postgres"] || nw.Capture == nil || !slices.Equal(nw.Capture.Forward, []string{"example.com"}) {
		t.Fatalf("network %+v", nw)
	}
	// Status says what capture enforces on containers, not the egress it overrides; web runs on the host.
	if inst.Policy["intercept api.tax.example"] != "-> postgres:5432 (https, http)" || !strings.HasPrefix(inst.Policy["capture"], "forward example.com") ||
		inst.Policy["api"] != "egress deny under capture (enforced)" || strings.Contains(inst.Policy["web"], "capture") {
		t.Fatalf("policy %v", inst.Policy)
	}
	if plan, _ = Resolve(web); !slices.Contains(Grants(plan), "capture forward example.com") ||
		!slices.Contains(Grants(plan), "intercept api.payments.example") || !slices.Contains(Grants(plan), "intercept api.tax.example") {
		t.Fatalf("grants %v", Grants(plan))
	}

	for network, want := range map[string]string{
		"network:\n  intercept:\n    api.payments.example: web:3000\n":                                                               "no container \"web\"",
		"network:\n  intercept:\n    api.payments.example: nope:80\n":                                                                "no container \"nope\"",
		"network:\n  intercept:\n    api.payments.example: api\n":                                                                    "container:port",
		"network:\n  intercept:\n    '*.payments.example': api:80\n":                                                                 "not a hostname",
		"network:\n  ca_bundle: { nope: false }\n":                                                                                   "no container \"nope\"",
		"network:\n  capture: sometimes\n":                                                                                           "use refuse, forward",
		"network:\n  capture: { forward: [bad_host] }\n":                                                                             "not a domain",
		"network:\n  egress:\n    api: { allow: [\"*.payments.example\"] }\n  intercept:\n    api.payments.example: postgres:5432\n": "egress of api also allows it",
	} {
		write(network)
		if _, err := Resolve(web); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", network, err, want)
		}
	}
	// With links, an allow list only conflicts where the container reaches the target.
	write("network:\n  egress:\n    api: { allow: [api.payments.example] }\n  links: [api -> postgres]\n  intercept:\n    api.payments.example: postgres:5432\n")
	if _, err := Resolve(web); err == nil {
		t.Error("api reaches postgres and allows the host: no conflict reported")
	}
}

// A workspace file says what a holt.yml would, for a repo that carries none:
// no preset's services, its own processes, and files linked into worktrees.
func TestWorkspaceMemberManifest(t *testing.T) {
	web, _ := shop(t)
	os.WriteFile(filepath.Join(web, "Gemfile"), []byte("gem \"rails\"\n"), 0o644) // detected as rails without preset:
	os.WriteFile(filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "shop.yml"), []byte(fmt.Sprintf(`name: shop
members:
  web:
    path: %s
    preset: none
    processes:
      web: bin/serve -p $PORT
      worker: bin/work
    link_files: [config/key]
`, web)), 0o644)
	plan, err := Resolve(web)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Services) != 0 {
		t.Fatalf("preset: none still brought services: %v", plan.Services)
	}
	procs := plan.Processes["web"]
	if procs["web"].Cmd != "bin/serve -p $PORT" || procs["worker"].Cmd != "bin/work" || len(procs) != 2 {
		t.Fatalf("processes %v", procs)
	}
	if !slices.Contains(plan.MemberLinks["web"], "config/key") || len(plan.MemberHooks["web"]["after_create"]) != 0 {
		t.Fatalf("links %v hooks %v", plan.MemberLinks["web"], plan.MemberHooks["web"])
	}
}

func TestUseReplacesComposeProfiles(t *testing.T) {
	web, _ := shop(t)
	os.WriteFile(filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces", "shop.yml"), []byte(fmt.Sprintf(`name: shop
members:
  web: { path: %s, preset: none }
compose_profiles: [mock]
`, web)), 0o644)
	plan, err := Resolve(web)
	if err != nil || !slices.Equal(plan.ComposeProfiles, []string{"mock"}) {
		t.Fatalf("the workspace's profiles: %v %v", plan.ComposeProfiles, err)
	}
	if err := registry.Update(func(r *registry.Registry) error {
		r.Instances[plan.Instance] = &registry.Instance{Name: plan.Instance, Workspace: "shop", Root: web}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Use(Target{Instance: plan.Instance}, []string{"real", "extra", "real"}); err != nil {
		t.Fatal(err)
	}
	if plan, err = Resolve(web); err != nil || !slices.Equal(plan.ComposeProfiles, []string{"extra", "real"}) {
		t.Fatalf("after holt use: %v %v", plan.ComposeProfiles, err)
	}
	if _, err := Use(Target{Instance: plan.Instance}, nil); err != nil {
		t.Fatal(err)
	}
	if plan, err = Resolve(web); err != nil || !slices.Equal(plan.ComposeProfiles, []string{"mock"}) {
		t.Fatalf("after --default: %v %v", plan.ComposeProfiles, err)
	}
}

// Scripts are the holt.yml's with the workspace file's over them, and a repo
// that joins a workspace after holt up has them before the next.
func TestScripts(t *testing.T) {
	main, _ := setup(t)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("scripts: { hi: echo hi, login: bin/login }\n"), 0o644)
	o := Orchestrator{Driver: &fakeDriver{ups: map[string][]string{}}}
	ctx := context.Background()
	check := func(inst *registry.Instance, want map[string]string) {
		t.Helper()
		if got, err := Scripts(inst, ""); err != nil || !maps.Equal(got, want) {
			t.Fatalf("got %v %v, want %v", got, err, want)
		}
	}
	alone, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	check(alone, map[string]string{"hi": "echo hi", "login": "bin/login"})
	dir := filepath.Join(os.Getenv("HOLT_CONFIG_DIR"), "workspaces")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "team.yml"), []byte("name: team\nmembers:\n  app: { path: "+main+", scripts: { login: team-login } }\n"), 0o644)
	over := map[string]string{"hi": "echo hi", "login": "team-login"}
	check(alone, over)
	joined, _, err := o.Up(ctx, main)
	if err != nil {
		t.Fatal(err)
	}
	if joined.Workspace != "team" {
		t.Fatalf("instance %+v", joined)
	}
	check(joined, over)
}
