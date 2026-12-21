package compose

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/pki"
	"github.com/mbroadhead/holt/internal/registry"
)

func renderDoc(t *testing.T, inst *registry.Instance, spec driver.Spec) map[string]any {
	t.Helper()
	out, err := Render(inst, spec)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func svcOf(doc map[string]any, name string) map[string]any {
	s, _ := doc["services"].(map[string]any)[name].(map[string]any)
	return s
}

func shopSpec(nw *driver.Network) (*registry.Instance, driver.Spec) {
	pg, _ := catalog.Get("postgres")
	inst := &registry.Instance{Name: "shop", Project: "shop", Ports: map[string]int{"postgres": 20001, "api": 20002, "mock": 20003}}
	return inst, driver.Spec{
		Services: []catalog.Resolved{{Service: pg, Version: "16"}},
		Apps: []driver.App{
			{Name: "api", Context: "/src/api", Port: 8000, Env: map[string]string{"SSL_CERT_FILE": "/own.pem"}},
			{Name: "mock", Context: "/src/mock", Port: 8080},
		},
		Network: nw,
	}
}

func TestInterceptLayout(t *testing.T) {
	nw := &driver.Network{
		Egress:     map[string]driver.Egress{"api": {Mode: "deny"}, "mock": {Mode: "deny"}, "postgres": {Mode: "deny"}},
		Links:      [][2]string{{"api", "mock"}, {"api", "postgres"}},
		Intercept:  []driver.Intercept{{Host: "api.payments.example", To: "mock", Port: 8080, HTTP: true}},
		NoCABundle: map[string]bool{"postgres": true},
	}
	inst, spec := shopSpec(nw)
	doc := renderDoc(t, inst, spec)

	front := svcOf(doc, interceptSvc)
	nets := front["networks"].(map[string]any)
	// The alias is only on the target's link networks: api reaches it, postgres does not.
	if len(nets) != 2 || nets[interceptSvc] != nil {
		t.Fatalf("front end networks %v", nets)
	}
	if a := nets["link-api--mock"].(map[string]any)["aliases"]; !slices.Equal(toStrings(a), []string{"api.payments.example"}) {
		t.Fatalf("aliases %v", a)
	}
	if doc["networks"].(map[string]any)[interceptSvc].(map[string]any)["internal"] != true {
		t.Fatal("the front end's own network is not internal")
	}
	caddyfile := doc["configs"].(map[string]any)[interceptSvc].(map[string]any)["content"].(string)
	for _, want := range []string{
		"https://api.payments.example {\n\ttls /holt/certs/api.payments.example.crt /holt/certs/api.payments.example.key\n",
		"http://api.payments.example {\n",
		"reverse_proxy http://mock:8080\n",
	} {
		if !strings.Contains(caddyfile, want) {
			t.Errorf("Caddyfile lacks %q:\n%s", want, caddyfile)
		}
	}

	api := svcOf(doc, "api")
	env := api["environment"].(map[string]any)
	if env["SSL_CERT_FILE"] != "/own.pem" || env["CURL_CA_BUNDLE"] != bundleTarget || env["NODE_EXTRA_CA_CERTS"] != bundleTarget {
		t.Fatalf("api env %v", env)
	}
	if !mounts(api, bundleTarget) || !mounts(api, bundleAlias) {
		t.Fatalf("api volumes %v", api["volumes"])
	}
	if pg := svcOf(doc, "postgres"); mounts(pg, bundleTarget) {
		t.Fatal("ca_bundle: false still mounted the bundle")
	}
	if _, ok := doc["services"].(map[string]any)[captureSvc]; ok {
		t.Fatal("capture without capture")
	}
	// Intercept's CA signs on the host: no container mounts its folder.
	for name, svc := range doc["services"].(map[string]any) {
		vols, _ := svc.(map[string]any)["volumes"].([]any)
		for _, v := range vols {
			if m, ok := v.(map[string]any); ok && strings.HasPrefix(fmt.Sprint(m["source"]), InterceptCADir(inst.Name)) {
				t.Fatalf("%s mounts intercept's CA: %v", name, m)
			}
		}
	}
}

// Intercept's leaves are signed by the instance's own CA, which goes into the
// containers' bundle and nowhere near the host's trust store or the leaves'
// folder, the one the front end mounts. A second up replaces nothing.
func TestPrepareTrustSignsWithTheInstancesOwnCA(t *testing.T) {
	state := t.TempDir()
	t.Setenv("HOLT_STATE_DIR", state)
	// The public roots, cached as if read from the system image: no docker here.
	public, _, err := pki.CaptureCA(t.TempDir(), "a public root")
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(state, "ca"), 0o755)
	os.WriteFile(filepath.Join(state, "ca", "system-roots.pem"), public, 0o644)

	inst := &registry.Instance{Name: "shop-main"}
	nw := &driver.Network{
		Egress:     map[string]driver.Egress{"api": {Mode: "deny"}, "mock": {Mode: "deny"}, "postgres": {Mode: "deny"}},
		Intercept:  []driver.Intercept{{Host: "api.payments.example", To: "mock", Port: 8080}},
		NoCABundle: map[string]bool{"postgres": true},
	}
	restart, err := prepareTrust(context.Background(), inst, nw)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(restart)
	if !slices.Equal(restart, []string{"api", interceptSvc, "mock"}) {
		t.Fatalf("restart %v", restart)
	}

	caPEM, err := os.ReadFile(filepath.Join(InterceptCADir(inst.Name), "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	leafPEM, _ := os.ReadFile(filepath.Join(interceptCerts(inst), "api.payments.example.crt"))
	b, _ := pem.Decode(leafPEM)
	if b == nil {
		t.Fatal("no leaf")
	}
	leaf, _ := x509.ParseCertificate(b.Bytes)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "api.payments.example", Roots: roots}); err != nil {
		t.Fatalf("the leaf does not verify against the instance's CA: %v", err)
	}
	if leaf.Issuer.CommonName != "holt intercept shop-main" {
		t.Fatalf("issued by %q", leaf.Issuer.CommonName)
	}
	bundle, _ := os.ReadFile(bundlePath(inst))
	if !strings.Contains(string(bundle), strings.TrimSpace(string(caPEM))) || !strings.Contains(string(bundle), strings.TrimSpace(string(public))) {
		t.Fatal("the bundle lacks the public roots or intercept's CA")
	}
	entries, _ := os.ReadDir(interceptCerts(inst))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "ca.") {
			t.Fatalf("the front end's folder holds %s", e.Name())
		}
	}

	if restart, err := prepareTrust(context.Background(), inst, nw); err != nil || len(restart) != 0 {
		t.Fatalf("a second up restarted %v: %v", restart, err)
	}
}

func TestCaptureLayout(t *testing.T) {
	nw := &driver.Network{
		Egress:  map[string]driver.Egress{"api": {Mode: "allow", Allow: []string{"example.com"}}, "mock": {Mode: "open"}},
		Capture: &driver.Capture{},
	}
	inst, spec := shopSpec(nw)
	doc := renderDoc(t, inst, spec)

	capture := svcOf(doc, captureSvc)
	nets := capture["networks"].(map[string]any)
	if _, ok := nets[outside]; ok || len(nets) != 3 {
		t.Fatalf("refusing capture networks %v", nets)
	}
	for i, c := range []string{"api", "mock", "postgres"} { // sorted, as applyPolicy numbers them
		subnet, ipRange, ip := captureNet(netBase(inst), i)
		if got := nets["ingress-"+c].(map[string]any)["ipv4_address"]; got != ip {
			t.Errorf("capture on ingress-%s at %v, want %s", c, got, ip)
		}
		ipam := doc["networks"].(map[string]any)["ingress-"+c].(map[string]any)["ipam"].(map[string]any)["config"].([]any)[0].(map[string]any)
		if ipam["subnet"] != subnet || ipam["ip_range"] != ipRange {
			t.Errorf("ingress-%s ipam %v", c, ipam)
		}
		svc := svcOf(doc, c)
		if !slices.Equal(toStrings(svc["dns"]), []string{ip}) {
			t.Errorf("%s dns %v", c, svc["dns"])
		}
		if _, ok := svc["depends_on"].(map[string]any)[captureSvc]; !ok {
			t.Errorf("%s does not wait for capture", c)
		}
		for _, n := range netNames(svc["networks"]) {
			if n == outside || strings.HasPrefix(n, "egress-") {
				t.Errorf("%s reaches %s under capture", c, n)
			}
		}
	}
	if _, ok := doc["services"].(map[string]any)["proxy-api"]; ok {
		t.Error("an allow-list proxy under capture")
	}
	if !mounts(svcOf(doc, "api"), bundleTarget) {
		t.Error("capture without the CA bundle")
	}
	conf := doc["configs"].(map[string]any)[captureSvc+"-conf"].(map[string]any)["content"].(string)
	if !strings.Contains(conf, `"forward":[]`) || !strings.Contains(conf, `"container":"api"`) {
		t.Errorf("capture conf %s", conf)
	}

	nw.Capture = &driver.Capture{Forward: []string{"*.example.com"}}
	doc = renderDoc(t, inst, spec)
	if _, ok := svcOf(doc, captureSvc)["networks"].(map[string]any)[outside]; !ok {
		t.Error("forwarding capture cannot reach outside")
	}
}

// Distinct projects land in distinct blocks, inside 10.128.0.0/9.
func TestCaptureNet(t *testing.T) {
	a, _, ipA := captureNet(hashBase("holt-shop"), 0)
	b, _, _ := captureNet(hashBase("holt-shop"), 1)
	c, _, _ := captureNet(hashBase("holt-other"), 0)
	if a == b || a == c || !strings.HasPrefix(a, "10.") || !strings.HasSuffix(a, "/28") || !strings.HasSuffix(ipA, ".14") {
		t.Fatalf("%s %s %s %s", a, b, c, ipA)
	}
	for _, p := range []string{"holt-shop", "holt-other", "x", ""} {
		_, _, ip := captureNet(hashBase(p), 63)
		if n := net.ParseIP(ip).To4(); n == nil || n[0] != 10 || n[1] < 128 {
			t.Fatalf("%q: %s outside 10.128.0.0/9", p, ip)
		}
	}
}

func mounts(svc map[string]any, target string) bool {
	vols, _ := svc["volumes"].([]any)
	return slices.ContainsFunc(vols, func(v any) bool {
		m, _ := v.(map[string]any)
		return m["target"] == target
	})
}

func netNames(v any) []string {
	switch n := v.(type) {
	case []any:
		return toStrings(n)
	case map[string]any:
		var out []string
		for k := range n {
			out = append(out, k)
		}
		return out
	}
	return nil
}

// A container behind an allow-list proxy reaches an intercepted host directly:
// the proxy would refuse it, since intercept and allow cannot both name it.
func TestInterceptedHostBypassesTheProxy(t *testing.T) {
	nw := &driver.Network{
		Egress:    map[string]driver.Egress{"api": {Mode: "allow", Allow: []string{"example.com"}}, "mock": {Mode: "deny"}, "postgres": {Mode: "deny"}},
		Intercept: []driver.Intercept{{Host: "api.payments.example", To: "mock", Port: 8080}},
	}
	inst, spec := shopSpec(nw)
	env := svcOf(renderDoc(t, inst, spec), "api")["environment"].(map[string]any)
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if v, _ := env[k].(string); !slices.Contains(strings.Split(v, ","), "api.payments.example") {
			t.Errorf("%s=%v", k, env[k])
		}
	}
}

func toStrings(v any) []string {
	l, _ := v.([]any)
	out := make([]string, len(l))
	for i, x := range l {
		out[i], _ = x.(string)
	}
	return out
}

// Each policy network without a subnet gets its own /27 of the instance's
// block, above what capture holds; one too large for a /27 is left to Docker.
func TestSmallSubnets(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	inst := &registry.Instance{Name: "shop", Net: 3}
	many := map[string]any{}
	services := map[string]any{"web": map[string]any{"networks": []string{"mesh", "ingress-web"}}}
	for i := range 29 {
		services[fmt.Sprintf("s%d", i)] = map[string]any{"networks": map[string]any{"crowd": nil}}
	}
	kept := map[string]any{"ipam": "capture's"}
	networks := map[string]any{"mesh": map[string]any{"internal": true}, "outside": map[string]any{}, "ingress-web": kept, "crowd": many}
	smallSubnets(inst, services, networks, 16)
	subnet := func(n string) string {
		ipam, _ := networks[n].(map[string]any)["ipam"].(map[string]any)
		if ipam == nil {
			return ""
		}
		return ipam["config"].([]any)[0].(map[string]any)["subnet"].(string)
	}
	// Block 3 counted from 1 is 10.128.8.0/22; sorted names take /27 slots from its top.
	if subnet("mesh") != "10.128.11.224/27" || subnet("outside") != "10.128.11.192/27" {
		t.Fatalf("mesh %s outside %s", subnet("mesh"), subnet("outside"))
	}
	if networks["mesh"].(map[string]any)["internal"] != true || kept["ipam"] != "capture's" || subnet("crowd") != "" {
		t.Fatalf("changed what it should keep: %v", networks)
	}
	if a, b := netBase(inst), netBase(&registry.Instance{Name: "shop", Net: 4}); a == b {
		t.Fatal("two blocks share a base")
	}

	// A network added or gone moves no other, and a new one takes no subnet the last file used.
	os.MkdirAll(filepath.Dir(file(inst)), 0o755)
	os.WriteFile(file(inst), []byte("networks:\n  gone: { ipam: { config: [ { subnet: 10.128.11.224/27 } ] } }\n"+
		"  mesh: { ipam: { config: [ { subnet: 10.128.11.192/27 } ] } }\n  outside: { ipam: { config: [ { subnet: 10.128.8.0/27 } ] } }\n"), 0o644)
	networks = map[string]any{"added": nil, "mesh": nil, "outside": nil}
	smallSubnets(inst, nil, networks, 16)
	if subnet("added") != "10.128.11.160/27" || subnet("mesh") != "10.128.11.192/27" || subnet("outside") != "10.128.11.128/27" {
		t.Fatalf("added %s mesh %s outside %s (whose old subnet capture's networks need)", subnet("added"), subnet("mesh"), subnet("outside"))
	}

	// A full block leaves new networks to Docker, and the ones it holds in place.
	var full strings.Builder
	full.WriteString("networks:\n")
	networks = map[string]any{"a-new": nil}
	for i := range 32 {
		fmt.Fprintf(&full, "  n%02d: { ipam: { config: [ { subnet: %s/27 } ] } }\n", i, ipv4(netBase(inst)+uint32(i)*32))
		networks[fmt.Sprintf("n%02d", i)] = map[string]any{}
	}
	os.WriteFile(file(inst), []byte(full.String()), 0o644)
	smallSubnets(inst, nil, networks, 0)
	if networks["a-new"] != nil || subnet("n00") != "10.128.8.0/27" || subnet("n31") != "10.128.11.224/27" {
		t.Fatalf("full block: a-new %v n00 %s n31 %s", networks["a-new"], subnet("n00"), subnet("n31"))
	}
}

// Only an instance with a network that gets a subnet, or another one, is stopped first.
func TestMovesNetwork(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	inst := &registry.Instance{Name: "shop"}
	doc := map[string]any{"networks": map[string]any{"new": nil, "mesh": map[string]any{
		"ipam": map[string]any{"config": []any{map[string]any{"subnet": "10.128.0.0/27"}}}}}}
	if movesNetwork(inst, doc) {
		t.Fatal("an instance with no file yet")
	}
	os.MkdirAll(filepath.Dir(file(inst)), 0o755)
	os.WriteFile(file(inst), []byte("networks:\n  mesh: { internal: true }\n"), 0o644)
	if !movesNetwork(inst, doc) {
		t.Fatal("mesh had no subnet and gets one")
	}
	os.WriteFile(file(inst), []byte("networks:\n  mesh: { ipam: { config: [ { subnet: 10.128.0.0/27 } ] } }\n"), 0o644)
	if movesNetwork(inst, doc) {
		t.Fatal("mesh already had that subnet")
	}
	os.WriteFile(file(inst), []byte("networks:\n  mesh: { ipam: { config: [ { subnet: 10.128.0.32/27 } ] } }\n"), 0o644)
	if !movesNetwork(inst, doc) {
		t.Fatal("mesh moves to another subnet")
	}
}

// An intercept whose container is in a profile that is off is left out.
func TestInterceptToAnAbsentContainer(t *testing.T) {
	inst, spec := shopSpec(&driver.Network{Egress: map[string]driver.Egress{}, Intercept: []driver.Intercept{{Host: "api.example.com", To: "absent", Port: 80}}})
	if doc := renderDoc(t, inst, spec); svcOf(doc, interceptSvc) != nil {
		t.Fatal("the front end runs for a container that is not there")
	}
}
