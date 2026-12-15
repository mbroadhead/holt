package caddy

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/mbroadhead/holt/internal/router"
)

func TestAddTLS(t *testing.T) {
	cfg := map[string]any{"apps": map[string]any{"http": map[string]any{"servers": map[string]any{server: map[string]any{}}}}}
	l, _ := net.Listen("tcp", ":0")
	free := l.Addr().(*net.TCPAddr).Port
	l.Close()
	TLSPorts = []int{free}
	addTLS(cfg, 8080)
	data, _ := json.Marshal(cfg)
	s := string(data)
	for _, want := range []string{
		`"trusted_proxies":{"ranges":["127.0.0.1/32","::1/128"],"source":"static"}`,
		`"install_trust":false`,
		`"on_demand":true`,
		`"module":"internal"`,
		`"*.localhost"`,
		`"tls_connection_policies":[{"match":{"remote_ip":{"ranges":["127.0.0.1/32","::1/128"]}}}]`,
		`"dial":"127.0.0.1:8080"`,
		`"listen":[":` + strconv.Itoa(free) + `"]`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("config lacks %s:\n%s", want, s)
		}
	}
	if strings.Contains(s, `"subjects":["*"`) || strings.Contains(s, `"example`) {
		t.Errorf("certificates must be for localhost names only: %s", s)
	}
}

// A route with subdomains also matches one label under its host, and sits
// after every other route, so a host another route names stays its own.
func TestSubdomainRoutesGoLast(t *testing.T) {
	data, _ := json.Marshal(caddyRoutes([]router.Route{
		{ID: "holt-a", Host: "shop.localhost", Upstream: "127.0.0.1:1", Subdomains: true},
		{ID: "holt-b", Host: "fix.shop.localhost", Upstream: "127.0.0.1:2"},
	}))
	s := string(data)
	wild, exact, last := strings.Index(s, `"host":["shop.localhost","*.shop.localhost"]`), strings.Index(s, `"host":["fix.shop.localhost"]`), strings.Index(s, "holt-catch-all")
	if wild < 0 || exact < 0 || !(exact < wild && wild < last) {
		t.Fatalf("want the worktree's route, then the subdomains', then the catch-all:\n%s", s)
	}
}
