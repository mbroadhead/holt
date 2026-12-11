package compose

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/egress"
	"github.com/mbroadhead/holt/internal/registry"
)

func TestPolicyLayout(t *testing.T) {
	pg, err := catalog.Get("postgres")
	if err != nil {
		t.Fatal(err)
	}
	inst := &registry.Instance{Name: "shop", Project: "shop", Ports: map[string]int{
		"postgres": 20001, "api": 20002, "web": 20003, "proxy-web": 20004,
	}}
	spec := driver.Spec{
		Services: []catalog.Resolved{{Service: pg, Version: "16"}},
		Apps:     []driver.App{{Name: "api", Context: "/src/api", Port: 8000, Env: map[string]string{"A": "1"}}},
		Network: &driver.Network{
			Egress: map[string]driver.Egress{
				"postgres": {Mode: "deny"},
				"api":      {Mode: "allow", Allow: []string{"example.com"}},
				"web":      {Mode: "allow", Allow: []string{"*.rubygems.org"}},
			},
			Links: [][2]string{{"api", "postgres"}},
			Host:  map[string]bool{"web": true},
		},
	}
	out, err := Render(inst, spec)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Ports       []string          `yaml:"ports"`
			Networks    []string          `yaml:"networks"`
			Environment map[string]string `yaml:"environment"`
			Command     []string          `yaml:"command"`
			Volumes     []any             `yaml:"volumes"`
		} `yaml:"services"`
		Networks map[string]struct {
			Internal bool `yaml:"internal"`
		} `yaml:"networks"`
		Configs map[string]struct {
			Content string `yaml:"content"`
		} `yaml:"configs"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	svc := doc.Services
	for _, c := range []string{"api", "postgres"} {
		if len(svc[c].Ports) != 0 || slices.Contains(svc[c].Networks, "outside") {
			t.Errorf("%s publishes or reaches outside: %+v", c, svc[c])
		}
	}
	if !slices.Equal(svc["api"].Networks, []string{"egress-api", "ingress-api", "link-api--postgres"}) {
		t.Errorf("api networks %v", svc["api"].Networks)
	}
	if !slices.Equal(svc["postgres"].Networks, []string{"ingress-postgres", "link-api--postgres"}) {
		t.Errorf("postgres networks %v", svc["postgres"].Networks)
	}
	gw := svc["gw-api"]
	if !slices.Equal(gw.Ports, []string{"127.0.0.1:20002:20002"}) || !slices.Equal(gw.Networks, []string{"pub-api", "ingress-api"}) ||
		!slices.Equal(gw.Command, []string{"sh", "-c", "exec socat TCP-LISTEN:20002,fork,reuseaddr TCP:api:8000"}) {
		t.Errorf("gw-api %+v", gw)
	}
	for name, n := range doc.Networks {
		if n.Internal == (name == "outside" || strings.HasPrefix(name, "pub-")) {
			t.Errorf("network %s internal=%v", name, n.Internal)
		}
	}
	if svc["api"].Environment["HTTPS_PROXY"] != "http://proxy-api:8888" || svc["api"].Environment["A"] != "1" ||
		!strings.Contains(svc["api"].Environment["NO_PROXY"], "postgres") {
		t.Errorf("api env %v", svc["api"].Environment)
	}
	if !slices.Equal(svc["proxy-api"].Networks, []string{"outside", "egress-api"}) || len(svc["proxy-api"].Ports) != 0 {
		t.Errorf("proxy-api %+v", svc["proxy-api"])
	}
	if !slices.Equal(svc["proxy-web"].Ports, []string{"127.0.0.1:20004:8888"}) {
		t.Errorf("proxy-web %+v", svc["proxy-web"])
	}
	if got := doc.Configs["proxy-api-filter"].Content; got != "^example\\.com$\n" {
		t.Errorf("api filter %q", got)
	}
	for _, o := range []string{"api", "web"} {
		v := svc["proxy-"+o].Volumes
		if len(v) != 1 {
			t.Errorf("proxy-%s volumes %v", o, v)
			continue
		}
		m, _ := v[0].(map[string]any)
		if m["source"] != egress.Path(registry.InstanceDir("shop"), o) || m["target"] != proxyLog ||
			!strings.Contains(doc.Configs["proxy-"+o+"-conf"].Content, `LogFile "`+proxyLog+`"`) {
			t.Errorf("proxy-%s log: %+v", o, v)
		}
	}
	if got := doc.Configs["proxy-web-filter"].Content; got != "^(.+\\.)?rubygems\\.org$\n" {
		t.Errorf("web filter %q", got)
	}
	if _, ok := svc["web"]; ok {
		t.Error("a host member got a container")
	}
}

func TestNoPolicyPublishesDirectly(t *testing.T) {
	pg, _ := catalog.Get("postgres")
	inst := &registry.Instance{Name: "x", Ports: map[string]int{"postgres": 20001}}
	out, _ := Render(inst, driver.Spec{Services: []catalog.Resolved{{Service: pg, Version: "16"}}})
	if !strings.Contains(string(out), "127.0.0.1:20001:5432") || strings.Contains(string(out), "gw-") {
		t.Fatalf("%s", out)
	}
}
