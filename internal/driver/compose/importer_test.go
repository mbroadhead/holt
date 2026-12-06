package compose

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

// importedDoc is what load returns for a file with two services.
func importedDoc() map[string]any {
	return numbers(map[string]any{
		"services": map[string]any{
			"db": map[string]any{
				"image": "mysql:5.7", "container_name": "app-db",
				"ports":    []any{map[string]any{"target": int64(3306), "published": "3306", "protocol": "tcp"}},
				"volumes":  []any{map[string]any{"type": "volume", "source": "data", "target": "/var/lib/mysql"}},
				"labels":   map[string]any{"team": "web"},
				"profiles": []any{"debug"},
			},
			"web": map[string]any{
				"image": "nginx",
				"ports": []any{
					map[string]any{"target": int64(80), "published": "8080", "protocol": "tcp"},
					map[string]any{"target": int64(53), "protocol": "udp"},
				},
			},
		},
		"volumes": map[string]any{"data": map[string]any{"name": "holt-x_data"}, "fixed": map[string]any{"name": "app_mysql"}, "ext": map[string]any{"external": true}},
		"networks": map[string]any{
			"default": map[string]any{"name": "holt-x_default"},
			"fixed":   map[string]any{"name": "app-sealed"},
			"shared":  map[string]any{"name": "app-sealed", "external": true},
		},
	}).(map[string]any)
}

func TestImportedServicesMoveToAllocatedPorts(t *testing.T) {
	inst := &registry.Instance{Name: "x", Ports: map[string]int{"db": 21000, "web": 21001, "web-53": 21002}}
	doc := map[string]any{"services": map[string]any{}}
	labels := map[string]string{"dev.holt.instance": "x"}
	if _, err := mergeImported(doc, importedDoc(), inst, labels, false); err != nil {
		t.Fatal(err)
	}
	svcs := doc["services"].(map[string]any)
	db, web := svcs["db"].(map[string]any), svcs["web"].(map[string]any)
	if _, ok := db["container_name"]; ok {
		t.Fatal("container_name kept; two instances would collide")
	}
	if got := strings.Join(web["ports"].([]string), " "); got != "127.0.0.1:21001:80 127.0.0.1:21002:53/udp" {
		t.Fatalf("web ports %s", got)
	}
	if l := db["labels"].(map[string]string); l["dev.holt.instance"] != "x" || l["dev.holt.service"] != "db" || l["team"] != "web" {
		t.Fatalf("labels %v", l)
	}
	vols := doc["volumes"].(map[string]any)
	if vols["data"].(map[string]any)["labels"] == nil || vols["ext"].(map[string]any)["labels"] != nil {
		t.Fatalf("volumes %v", vols)
	}
	if n := vols["fixed"].(map[string]any)["name"]; n != Project(inst)+"_fixed" {
		t.Fatalf("fixed volume name %v: every instance would share it", n)
	}
	if n := vols["ext"].(map[string]any)["name"]; n != nil {
		t.Fatalf("external volume renamed to %v", n)
	}
	nets, _ := doc["networks"].(map[string]any)
	for _, key := range []string{"default", "fixed", "shared"} {
		n, _ := nets[key].(map[string]any)
		if n["name"] != Project(inst)+"_"+key || n["external"] != nil {
			t.Fatalf("network %s is %v: every instance would share it", key, n)
		}
	}
	if _, ok := db["profiles"]; ok {
		t.Fatal("profiles kept: docker compose up would skip the service")
	}
	if pub := published(importedDoc()); len(pub["web"]) != 2 || pub["db"][0] != 3306 {
		t.Fatalf("published %v", pub)
	}
}

func TestImportedServicesUnderPolicy(t *testing.T) {
	inst := &registry.Instance{Name: "x", Ports: map[string]int{"db": 21000, "web": 21001, "web-53": 21002}}
	spec := driver.Spec{Network: &driver.Network{Egress: map[string]driver.Egress{"db": {Mode: "deny"}, "web": {Mode: "deny"}}}}
	out, err := render(inst, spec, importedDoc())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Ports   []string
			Command []string
		}
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "holt-x_default") || len(doc.Services["db"].Ports) != 0 || len(doc.Services["web"].Ports) != 0 {
		t.Fatalf("a container publishes past its gateway, or sits on the file's network:\n%s", out)
	}
	if gw := doc.Services["gw-db"]; !slices.Equal(gw.Ports, []string{"127.0.0.1:21000:21000"}) ||
		!slices.Equal(gw.Command, []string{"sh", "-c", "exec socat TCP-LISTEN:21000,fork,reuseaddr TCP:db:3306"}) {
		t.Fatalf("gw-db %+v", gw)
	}
	// Two ports, one of them UDP: one gateway, one socat each.
	if gw := doc.Services["gw-web"]; !slices.Equal(gw.Ports, []string{"127.0.0.1:21001:21001", "127.0.0.1:21002:21002/udp"}) ||
		!slices.Equal(gw.Command, []string{"sh", "-c", "socat TCP-LISTEN:21001,fork,reuseaddr TCP:web:80 & p0=$$!; " +
			"socat UDP4-RECVFROM:21002,fork,reuseaddr UDP4:web:53 & p1=$$!; " +
			"trap 'kill $$p0 $$p1; exit 0' TERM INT; while kill -0 $$p0 2>/dev/null && kill -0 $$p1 2>/dev/null; do sleep 1; done; exit 1"}) {
		t.Fatalf("gw-web %+v", gw)
	}
}

// web and its replica both build app-web:local: every instance, and the
// repo's own compose project, would build over that one tag.
func TestImportedBuildsGetTheInstancesImage(t *testing.T) {
	inst := &registry.Instance{Name: "x", Ports: map[string]int{}}
	imported := map[string]any{"services": map[string]any{
		"web":     map[string]any{"image": "app-web:local", "build": map[string]any{"context": "/a"}},
		"replica": map[string]any{"image": "app-web:local", "build": map[string]any{"context": "/a"}},
		"runner":  map[string]any{"image": "app-web:local"},
		"db":      map[string]any{"image": "mysql:5.7"},
	}}
	doc := map[string]any{"services": map[string]any{}}
	if _, err := mergeImported(doc, imported, inst, map[string]string{}, false); err != nil {
		t.Fatal(err)
	}
	svcs := doc["services"].(map[string]any)
	for _, name := range []string{"web", "replica"} {
		if img, ok := svcs[name].(map[string]any)["image"]; ok {
			t.Fatalf("%s builds into %v, a tag every instance shares", name, img)
		}
	}
	// Sorted, replica builds first: runner runs that build.
	if img := svcs["runner"].(map[string]any)["image"]; img != "holt-x-replica" {
		t.Fatalf("runner runs %v", img)
	}
	if img := svcs["db"].(map[string]any)["image"]; img != "mysql:5.7" {
		t.Fatalf("a pulled image changed to %v", img)
	}
}
