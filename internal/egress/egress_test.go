package egress

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/workspace"
)

func TestParse(t *testing.T) {
	f, err := os.Open("testdata/tinyproxy.log") // lines from tinyproxy 1.11.2, one interleaved
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rs, err := Parse(f, "shop", "api", time.Date(2026, 12, 10, 19, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rs {
		got = append(got, strings.Join([]string{r.Method, r.Host, strconv.Itoa(r.Port), r.Decision}, " "))
	}
	want := []string{
		"CONNECT example.com 443 allowed",
		"CONNECT telemetry.invalid.test 443 refused",
		"GET example.com 80 allowed",
		"GET nope.test 80 refused",
		"CONNECT example.com 8443 refused",
		"CONNECT nx.invalid 443 failed",
		"GET slow.example 8080 pending",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if r := rs[0]; !r.Time.Equal(time.Date(2026, 12, 10, 18, 29, 57, 443e6, time.UTC)) || r.Instance != "shop" || r.Container != "api" {
		t.Fatalf("first record %+v", r)
	}
}

func TestStampYear(t *testing.T) {
	// A Dec 31 line read on Jan 1 is last year's.
	if got := stamp("Dec 31 23:59:59.000", time.Date(2027, 1, 1, 0, 5, 0, 0, time.UTC)); got.Year() != 2026 {
		t.Fatalf("year %d", got.Year())
	}
}

func TestPrepareRolls(t *testing.T) {
	dir := t.TempDir()
	if err := Prepare(dir, []string{"api"}); err != nil {
		t.Fatal(err)
	}
	p := Path(dir, "api")
	// The proxy writes as nobody; the folder is what keeps other users out.
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o666 {
		t.Fatalf("log not created 0666: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Dir(p)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("egress dir not 0700: %v %v", fi, err)
	}
	line := "CONNECT   Dec 10 18:29:57.443 [1]: Request (file descriptor 5): CONNECT a.example:443 HTTP/1.1\n"
	for range 2 { // two runs: both end up in .1, the log is empty
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Prepare(dir, []string{"api"}); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(p); len(b) != 0 {
		t.Fatalf("log not truncated: %q", b)
	}
	if b, _ := os.ReadFile(p + ".1"); string(b) != line+line {
		t.Fatalf(".1 = %q", b)
	}
	cur, _ := Read(dir, "shop", false)
	all, _ := Read(dir, "shop", true)
	if len(cur) != 0 || len(all) != 2 || all[0].Container != "api" {
		t.Fatalf("read: %d current, %d all", len(cur), len(all))
	}
	if _, err := os.Stat(filepath.Join(dir, "egress")); err != nil {
		t.Fatal(err)
	}
}

func TestReportAndSuggest(t *testing.T) {
	// Lines as capture.py writes them (from a run against mitmproxy 11.1.3).
	log := `{"time": "2026-12-10T18:45:11.344Z", "instance": "shop", "container": "api", "host": "api.payments.example", "port": 0, "method": "DNS", "decision": "captured"}
{"time": "2026-12-10T18:45:11.793Z", "instance": "shop", "container": "api", "host": "api.payments.example", "port": 443, "method": "POST", "path": "/v1/charges", "status": 502, "decision": "refused"}
{"time": "2026-12-10T18:45:11.800Z", "instance": "shop", "container": "api", "host": "api.payments.example", "port": 443, "method": "POST", "path": "/v1/charges", "status": 502, "decision": "refused"}
{"time": "2026-12-10T18:45:12.489Z", "instance": "shop", "container": "worker", "host": "smtp.example.org", "port": 0, "method": "DNS", "decision": "captured"}
{"time": "2026-12-10T18:45:12.489Z", "instance": "shop", "container": "worker", "host": "smtp.example.org", "port": 587, "method": "TCP", "decision": "refused"}
{"time": "2026-12-10T18:45:13.000Z", "instance": "shop", "container": "api", "host": "telemetry.example", "port": 0, "method": "DNS", "decision": "captured"}
{"time": "2026-12-10T18:45:14.000Z", "instance": "shop", "container": "worker", "host": "", "port": 5432, "method": "TCP", "decision": "refused"}
not json
`
	rs, err := ParseJSONL(strings.NewReader(log))
	if err != nil || len(rs) != 7 {
		t.Fatalf("%d records, %v", len(rs), err)
	}
	hosts := Report(rs)
	if len(hosts) != 4 || hosts[0].Host != "api.payments.example" || hosts[0].Connections != 2 || hosts[0].Lookups != 1 ||
		!hosts[0].HTTP || len(hosts[0].Samples) != 1 || hosts[0].Samples[0] != "POST /v1/charges" {
		t.Fatalf("report %+v", hosts)
	}
	got := Suggest(hosts)
	for _, want := range []string{
		"    api.payments.example: TODO-mock:8080   # 2 connections from api, port 443: POST /v1/charges\n",
		"    worker: { allow: [smtp.example.org] }\n",
		"    api: { allow: [telemetry.example] }\n",
		"1 lookups from api, no connection",
		"# Not in the draft: 1 connections from worker, port 5432 that no lookup named",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("suggest lacks %q:\n%s", want, got)
		}
	}
	var doc struct{ Network workspace.Network }
	if err := yaml.Unmarshal([]byte(got), &doc); err != nil || doc.Network.Intercept["api.payments.example"].To != "TODO-mock" ||
		doc.Network.Egress["worker"].Allow[0] != "smtp.example.org" {
		t.Fatalf("the draft does not read as a network section: %v %+v", err, doc.Network)
	}
}
