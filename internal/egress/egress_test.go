package egress

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("log not created 0600: %v %v", fi, err)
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
