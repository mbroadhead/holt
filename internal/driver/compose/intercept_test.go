package compose

import (
	"net"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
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
		subnet, ipRange, ip := captureNet(Project(inst), i)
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
	a, _, ipA := captureNet("holt-shop", 0)
	b, _, _ := captureNet("holt-shop", 1)
	c, _, _ := captureNet("holt-other", 0)
	if a == b || a == c || !strings.HasPrefix(a, "10.") || !strings.HasSuffix(a, "/28") || !strings.HasSuffix(ipA, ".14") {
		t.Fatalf("%s %s %s %s", a, b, c, ipA)
	}
	for _, p := range []string{"holt-shop", "holt-other", "x", ""} {
		_, _, ip := captureNet(p, 63)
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
