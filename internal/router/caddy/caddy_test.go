package caddy

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"testing"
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
