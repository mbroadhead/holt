package orchestrator

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

// A route names a service and a container port, so it never depends on the
// order of ports:, and every mistake fails with what is there.
func TestRouteKeys(t *testing.T) {
	mp, err := catalog.Get("mailpit")
	if err != nil {
		t.Fatal(err)
	}
	published := map[string][]int{
		"app":       {80},
		"mailpit":   {1025, 8025}, // SMTP first: 8025 still routes
		"db":        {3306},
		"paya-sftp": {22},
		"quiet":     {},
	}
	plan := func(routes string) Plan {
		var r map[string]manifest.RoutePorts
		if err := yaml.Unmarshal([]byte(routes), &r); err != nil {
			t.Fatal(err)
		}
		return Plan{Routes: r, MemberWeb: map[string]string{"achsite": "app"},
			Members:  map[string]registry.Member{"achsite": {}},
			Services: []catalog.Resolved{{Service: mp, Version: "1"}}}
	}
	got, err := routeKeys(plan("{mailpit: 8025}"), published)
	if err != nil || !maps.Equal(got, map[string]string{"mailpit": "mailpit-8025"}) {
		t.Fatalf("got %v %v", got, err)
	}
	got, err = routeKeys(plan("{mailpit: [8025, 1025]}"), published)
	if err != nil || !maps.Equal(got, map[string]string{"mailpit": "mailpit-8025", "mailpit-1025": "mailpit"}) {
		t.Fatalf("a list: got %v %v", got, err)
	}
	// A catalog service of a name no compose file uses: its container ports.
	p := plan("{mailpit: 8025}")
	got, err = routeKeys(p, map[string][]int{"app": {80}})
	if err != nil || !maps.Equal(got, map[string]string{"mailpit": "mailpit-web"}) {
		t.Fatalf("catalog: got %v %v", got, err)
	}
	for routes, want := range map[string]string{
		"{mailpit: 8080}": "mailpit publishes container port 1025 and 8025, not 8080",
		"{mailpt: 8025}":  "no compose or catalog service named mailpt (there are: app, db, mailpit, paya-sftp, quiet)",
		"{quiet: 80}":     "quiet publishes no port",
		"{app: 80}":       "app:80 is the web_port of achsite",
		"{db: [3306, 1]}": "db publishes container port 3306, not 1",
	} {
		if _, err := routeKeys(plan(routes), published); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", routes, err, want)
		}
	}
	p = plan("{achsite: 80}")
	if _, err := routeKeys(p, map[string][]int{"achsite": {80}}); err == nil || !strings.Contains(err.Error(), "hostname of member achsite") {
		t.Errorf("member clash: %v", err)
	}
	if _, err := routeKeys(plan("{mail.dev: 8025}"), map[string][]int{"mail.dev": {8025}}); err == nil || !strings.Contains(err.Error(), "no hostname label") {
		t.Errorf("a dotted name: %v", err)
	}
	// A service a compose file defines in a profile that is off: no route, no error.
	dir := t.TempDir()
	f := filepath.Join(dir, "compose.yml")
	os.WriteFile(f, []byte("services:\n  app: {image: x}\n  mailpit: {image: y, profiles: [mail]}\n"), 0o644)
	p = plan("{mailpit: 8025}")
	p.Services, p.ComposeFiles = nil, []string{f}
	var got2 map[string]string
	out := captureStderr(t, func() { got2, err = routeKeys(p, map[string][]int{"app": {80}}) })
	if err != nil || len(got2) != 0 || !strings.Contains(out, "mailpit runs in no compose profile that is on") {
		t.Errorf("profile off: %v %v %q", got2, err, out)
	}
	// One an include only compose can read may define: the same.
	os.WriteFile(f, []byte("include: [\"${DIR:-sub}/mail.yml\"]\nservices:\n  app: {image: x}\n"), 0o644)
	out = captureStderr(t, func() { got2, err = routeKeys(p, map[string][]int{"app": {80}}) })
	if err != nil || len(got2) != 0 || !strings.Contains(out, "no compose service named mailpit runs") {
		t.Errorf("unread include: %v %v %q", got2, err, out)
	}
	// A port published over tcp and then udp routes to the first.
	got, err = routeKeys(Plan{Routes: map[string]manifest.RoutePorts{"app": {8080}}}, map[string][]int{"app": {8080, 8080}})
	if err != nil || got["app"] != "app" {
		t.Errorf("tcp and udp: %v %v", got, err)
	}
	var bad map[string]manifest.RoutePorts
	for _, y := range []string{"{a: x}", "{a: 0}", "{a: [80, 80]}", "{a: []}"} {
		if err := yaml.Unmarshal([]byte(y), &bad); err == nil {
			t.Errorf("%s parsed", y)
		}
	}
}

// A route's host sits beside the members' in a workspace, under the
// checkout's in a single project, and joins the instance's routes.
func TestRouteHosts(t *testing.T) {
	ws := &registry.Instance{Name: "ach-x", Workspace: "ach", Label: "x", Member: "achsite",
		Hosts: map[string]string{"achsite": "achsite.x.ach.localhost"}, Routes: map[string]string{"mailpit": "mailpit"},
		Ports: map[string]int{"achsite": 20003, "mailpit": 20020}}
	if h := router.RouteHost(ws, "mailpit"); h != "mailpit.x.ach.localhost" {
		t.Fatal(h)
	}
	ws.Label = ""
	if h := router.RouteHost(ws, "mailpit"); h != "mailpit.ach.localhost" {
		t.Fatal(h)
	}
	single := &registry.Instance{Name: "shop-feat", Project: "shop", Branch: "feat/cart", Routes: map[string]string{"mailpit": "mailpit"},
		Ports: map[string]int{"web": 20000, "mailpit": 20001}}
	if h := router.RouteHost(single, "mailpit"); h != "mailpit.feat-cart.shop.localhost" {
		t.Fatal(h)
	}
	hosts := map[string]string{}
	for _, r := range router.InstanceRoutes(single) {
		hosts[r.Host] = r.Upstream
	}
	if hosts["feat-cart.shop.localhost"] != "127.0.0.1:20000" || hosts["mailpit.feat-cart.shop.localhost"] != "127.0.0.1:20001" {
		t.Fatalf("routes %v", hosts)
	}
}

// The probe warns of a port that answers in something other than HTTP.
func TestProbeRoutes(t *testing.T) {
	smtp, _ := net.Listen("tcp", "127.0.0.1:0")
	defer smtp.Close()
	go func() {
		for {
			c, err := smtp.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("220 mailpit ESMTP\r\n"))
			c.Close()
		}
	}()
	web, _ := net.Listen("tcp", "127.0.0.1:0")
	defer web.Close()
	go http.Serve(web, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }))
	defer func(d time.Duration) { routeProbeFor = d }(routeProbeFor)
	routeProbeFor = time.Second
	inst := &registry.Instance{Routes: map[string]string{"mail": "smtp", "ui": "web"},
		Ports: map[string]int{"smtp": smtp.Addr().(*net.TCPAddr).Port, "web": web.Addr().(*net.TCPAddr).Port}}
	out := captureStderr(t, func() { probeRoutes(inst) })
	if !strings.Contains(out, "routes: mail did not answer HTTP") || strings.Contains(out, "routes: ui") {
		t.Fatalf("warnings: %q", out)
	}
}

func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	f()
	os.Stderr = old
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

// A single project's route and a worktree's host can be the same name: the
// second to come up is refused, whichever it is.
func TestHostClash(t *testing.T) {
	main := &registry.Instance{Name: "myapp", Project: "myapp", Main: true, State: "up",
		Routes: map[string]string{"mailpit": "mailpit"}, Ports: map[string]int{"web": 20000, "mailpit": 20001}}
	wt := &registry.Instance{Name: "myapp-mailpit", Project: "myapp", Branch: "mailpit", State: "up", Ports: map[string]int{"web": 20002}}
	other := &registry.Instance{Name: "myapp-feat", Project: "myapp", Branch: "feat", State: "up", Ports: map[string]int{"web": 20003}}
	r := &registry.Registry{Instances: map[string]*registry.Instance{"myapp": main, "myapp-mailpit": wt, "myapp-feat": other}}
	for _, cur := range []*registry.Instance{main, wt} {
		if err := hostClash(r, cur); err == nil || !strings.Contains(err.Error(), "mailpit.myapp.localhost would route to both") {
			t.Errorf("%s: %v", cur.Name, err)
		}
	}
	if err := hostClash(r, other); err != nil {
		t.Errorf("no clash: %v", err)
	}
	// Hosts no routes: entry made are left as before: the last up wins.
	slash := &registry.Instance{Name: "myapp-feat-x", Project: "myapp", Branch: "feat/x", State: "up", Ports: map[string]int{"web": 20004}}
	dash := &registry.Instance{Name: "myapp-feat-x-2", Project: "myapp", Branch: "feat-x", State: "up", Ports: map[string]int{"web": 20005}}
	r.Instances["myapp-feat-x"], r.Instances["myapp-feat-x-2"] = slash, dash
	if err := hostClash(r, dash); err != nil {
		t.Errorf("two branches of one slug, no routes: %v", err)
	}
	wt.State = "down"
	if err := hostClash(r, main); err != nil {
		t.Errorf("a down instance routes nothing: %v", err)
	}
}

// A route an earlier up dropped from routes: goes on the next up, from the
// router's own list, and no other instance's route goes with it.
func TestUnrouteStale(t *testing.T) {
	inst := &registry.Instance{Name: "myapp", Routes: map[string]string{"mailpit": "mailpit"}}
	rt := &fakeRouter{routes: map[string]router.Route{}}
	for _, id := range []string{"holt-route.myapp.mailpit", "holt-route.myapp.old", "holt-route.myapp-x.old", "holt-myapp-web"} {
		rt.routes[id] = router.Route{ID: id}
	}
	Orchestrator{Router: rt}.unrouteStale(context.Background(), inst)
	got := slices.Sorted(maps.Keys(rt.routes))
	if want := []string{"holt-myapp-web", "holt-route.myapp-x.old", "holt-route.myapp.mailpit"}; !slices.Equal(got, want) {
		t.Fatalf("routes left %v, want %v", got, want)
	}
}

// down and destroy take the route of an entry dropped before a failed up.
func TestDownTakesARouteAFailedUpLeft(t *testing.T) {
	main, _ := setup(t)
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services: { mailpit: {} }\nroutes: { mailpit: 8025 }\n"), 0o644)
	f := &fakeDriver{ups: map[string][]string{}}
	rt := &fakeRouter{routes: map[string]router.Route{}}
	o := Orchestrator{Driver: f, Router: rt}
	ctx := context.Background()
	if _, _, err := o.Up(ctx, main); err != nil {
		t.Fatal(err)
	}
	if _, ok := rt.routes["holt-route.myapp.mailpit"]; !ok {
		t.Fatalf("not routed: %v", rt.routes)
	}
	os.WriteFile(filepath.Join(main, "holt.yml"), []byte("services: { mailpit: {} }\n"), 0o644)
	f.fail = errors.New("docker is down")
	if _, _, err := o.Up(ctx, main); err == nil {
		t.Fatal("up passed")
	}
	f.fail = nil
	if _, err := o.Down(ctx, Target{Dir: main}); err != nil {
		t.Fatal(err)
	}
	if len(rt.routes) != 0 {
		t.Fatalf("routes left: %v", rt.routes)
	}
}
