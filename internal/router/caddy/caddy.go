// Package caddy runs one shared Caddy per machine and edits its routes live
// through the admin API, so starting a worktree never restarts the router.
package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

const (
	Admin     = "localhost:2019"
	server    = "holt"
	tlsServer = "holt-tls"
)

// ErrNoCaddy means the binary is missing.
var ErrNoCaddy = errors.New("caddy is not installed: run `mise use -g caddy`, or install it with your package manager")

type Router struct {
	// Routes returns the routes to load when the router starts.
	Routes func() ([]router.Route, error)
}

var client = &http.Client{Timeout: 5 * time.Second}

func dir() string { return filepath.Join(registry.StateDir(), "router") }

// Running reports whether holt's Caddy answers on the admin port.
func Running(ctx context.Context) bool {
	_, err := listen(ctx)
	return err == nil
}

func (r Router) Ensure(ctx context.Context) error {
	if _, err := listen(ctx); err == nil {
		return upgrade(ctx)
	} else if !errors.Is(err, router.ErrDown) {
		return err
	}
	bin, err := exec.LookPath("caddy")
	if err != nil {
		return ErrNoCaddy
	}
	port := 0
	for _, p := range []int{80, 8080} {
		if Usable(p) {
			port = p
			break
		}
	}
	if port == 0 {
		return errors.New("ports 80 and 8080 are both taken; free one and run holt router up")
	}
	var routes []router.Route
	if r.Routes != nil {
		if routes, err = r.Routes(); err != nil {
			return err
		}
	}
	cfg := map[string]any{
		"admin": map[string]any{"listen": Admin},
		"apps": map[string]any{"http": map[string]any{"servers": map[string]any{server: map[string]any{
			// macOS lets a user bind :80 on every address but not 127.0.0.1:80,
			// so the server listens everywhere and each route matches loopback
			// clients only.
			"@id":             owner(),
			"listen":          []string{fmt.Sprintf(":%d", port)},
			"routes":          caddyRoutes(routes),
			"automatic_https": map[string]any{"disable": true},
		}}}},
	}
	addTLS(cfg, port)
	if err := os.MkdirAll(dir(), 0o755); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(cfg, "", "  ")
	cfgPath := filepath.Join(dir(), "caddy.json")
	if err := os.WriteFile(cfgPath, data, 0o644); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(dir(), "caddy.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(bin, "run", "--config", cfgPath)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlives this holt command
	if err := cmd.Start(); err != nil {
		return err
	}
	os.WriteFile(filepath.Join(dir(), "caddy.pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		select {
		case err := <-exited:
			return fmt.Errorf("caddy exited at start (%v); see %s", err, logf.Name())
		default:
		}
		if _, err := listen(ctx); err == nil {
			return nil
		}
	}
	return fmt.Errorf("caddy did not answer on %s within 10s; see %s", Admin, logf.Name())
}

func (Router) Upsert(ctx context.Context, rt router.Route) error {
	if _, err := listen(ctx); err != nil {
		return err
	}
	if err := remove(ctx, rt.ID); err != nil {
		return err
	}
	body, _ := json.Marshal(caddyRoute(rt))
	// PUT on an index inserts there, keeping the catch-all last.
	at := 0
	if rt.Subdomains {
		// After every route there is, so a host another route names stays its own:
		// a worktree's <branch>.<project>.localhost under *.<project>.localhost.
		out, err := call(ctx, http.MethodGet, "/config/apps/http/servers/"+server+"/routes", nil)
		if err != nil {
			return err
		}
		var rs []json.RawMessage
		if err := json.Unmarshal(out, &rs); err != nil {
			return err
		}
		at = max(len(rs)-1, 0)
	}
	_, err := call(ctx, http.MethodPut, fmt.Sprintf("/config/apps/http/servers/%s/routes/%d", server, at), body)
	return err
}

func (Router) Remove(ctx context.Context, id string) error {
	if _, err := listen(ctx); err != nil {
		return err
	}
	return remove(ctx, id)
}

func (Router) Rebuild(ctx context.Context, rs []router.Route) error {
	if _, err := listen(ctx); err != nil {
		return err
	}
	body, _ := json.Marshal(caddyRoutes(rs))
	_, err := call(ctx, http.MethodPatch, "/config/apps/http/servers/"+server+"/routes", body)
	return err
}

// URL is http://host, with the router's port when it is not 80.
func (Router) IDs(ctx context.Context) ([]string, error) {
	out, err := call(ctx, http.MethodGet, "/config/apps/http/servers/"+server+"/routes", nil)
	if err != nil {
		return nil, err
	}
	var rs []struct {
		ID string `json:"@id"`
	}
	if err := json.Unmarshal(out, &rs); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rs))
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func (Router) URL(ctx context.Context, host string) (string, error) {
	port, err := listen(ctx)
	if err != nil {
		return "", err
	}
	if port == 80 {
		return "http://" + host, nil
	}
	return fmt.Sprintf("http://%s:%d", host, port), nil
}

// Stop asks Caddy to exit.
func Stop(ctx context.Context) error {
	if _, err := listen(ctx); errors.Is(err, router.ErrDown) {
		return nil
	} else if err != nil {
		return err
	}
	_, err := call(ctx, http.MethodPost, "/stop", nil)
	return err
}

// Hosts lists the routed hostnames and their upstreams, sorted.
func Hosts(ctx context.Context) ([][2]string, error) {
	if _, err := listen(ctx); err != nil {
		return nil, err
	}
	out, err := call(ctx, http.MethodGet, "/config/apps/http/servers/"+server+"/routes", nil)
	if err != nil {
		return nil, err
	}
	var rs []struct {
		Match  []struct{ Host []string } `json:"match"`
		Handle []struct {
			Upstreams []struct{ Dial string } `json:"upstreams"`
		} `json:"handle"`
	}
	if err := json.Unmarshal(out, &rs); err != nil {
		return nil, err
	}
	var hosts [][2]string
	for _, r := range rs {
		if len(r.Match) == 0 || len(r.Match[0].Host) == 0 || len(r.Handle) == 0 || len(r.Handle[0].Upstreams) == 0 {
			continue
		}
		hosts = append(hosts, [2]string{r.Match[0].Host[0], r.Handle[0].Upstreams[0].Dial})
	}
	sort.Slice(hosts, func(i, j int) bool { return hosts[i][0] < hosts[j][0] })
	return hosts, nil
}

// loopback is who may use a route; anyone else falls through to the catch-all.
var loopback = map[string]any{"ranges": []string{"127.0.0.1/32", "::1/128"}}

func caddyRoute(rt router.Route) map[string]any {
	hosts := []string{rt.Host}
	if rt.Subdomains {
		hosts = append(hosts, "*."+rt.Host) // one label: Caddy's * crosses no dot
	}
	return map[string]any{
		"@id":      rt.ID,
		"match":    []any{map[string]any{"host": hosts, "remote_ip": loopback}},
		"handle":   []any{map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]any{"dial": rt.Upstream}}}},
		"terminal": true,
	}
}

func caddyRoutes(rs []router.Route) []any {
	// Routes with subdomains last, as Upsert puts them.
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].Subdomains != rs[j].Subdomains {
			return rs[j].Subdomains
		}
		return rs[i].ID < rs[j].ID
	})
	out := []any{}
	for _, r := range rs {
		out = append(out, caddyRoute(r))
	}
	return append(out, map[string]any{
		"@id": "holt-catch-all",
		"handle": []any{map[string]any{
			"handler": "static_response", "status_code": 404,
			"body": "No holt instance answers for {http.request.host}: run holt up in its checkout, or holt router status.\n",
		}},
	})
}

// TLSPorts are tried in order for HTTPS.
var TLSPorts = []int{443, 8443, 9443}

// addTLS adds HTTPS: a second server that terminates TLS with certificates
// from Caddy's own CA, issued on demand for *.localhost names only, to
// loopback clients only, and forwards to the HTTP server with
// X-Forwarded-Proto: https, which the HTTP server trusts from loopback.
// Caddy never installs its root by itself; holt router trust does, once.
func addTLS(cfg map[string]any, httpPort int) {
	tlsPort := 0
	for _, p := range TLSPorts {
		if Usable(p) {
			tlsPort = p
			break
		}
	}
	apps := cfg["apps"].(map[string]any)
	servers := apps["http"].(map[string]any)["servers"].(map[string]any)
	servers[server].(map[string]any)["trusted_proxies"] = map[string]any{"source": "static", "ranges": loopback["ranges"]}
	if tlsPort == 0 {
		return // HTTP still works; holt router status says HTTPS is off
	}
	cfg["storage"] = map[string]any{"module": "file_system", "root": filepath.Join(dir(), "data")}
	apps["pki"] = map[string]any{"certificate_authorities": map[string]any{"local": map[string]any{"install_trust": false}}}
	apps["tls"] = map[string]any{"automation": map[string]any{"policies": []any{map[string]any{
		"subjects":  []string{"localhost", "*.localhost", "*.*.localhost", "*.*.*.localhost", "*.*.*.*.localhost"},
		"issuers":   []any{map[string]any{"module": "internal"}},
		"on_demand": true,
	}}}}
	servers[tlsServer] = map[string]any{
		"listen":                  []string{fmt.Sprintf(":%d", tlsPort)},
		"automatic_https":         map[string]any{"disable": true},
		"tls_connection_policies": []any{map[string]any{"match": map[string]any{"remote_ip": loopback}}},
		"routes": []any{map[string]any{
			"match":  []any{map[string]any{"remote_ip": loopback}},
			"handle": []any{map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]any{"dial": fmt.Sprintf("127.0.0.1:%d", httpPort)}}}},
		}},
	}
}

// TLSPort is the HTTPS port, 0 when the running router serves no HTTPS.
func TLSPort(ctx context.Context) int {
	out, err := call(ctx, http.MethodGet, "/config/apps/http/servers/"+tlsServer+"/listen", nil)
	if err != nil {
		return 0
	}
	var addrs []string
	if json.Unmarshal(out, &addrs) != nil || len(addrs) == 0 {
		return 0
	}
	_, p, _ := net.SplitHostPort(addrs[0])
	n, _ := strconv.Atoi(p)
	return n
}

// TLSURL is https://host, with the port when it is not 443; empty without HTTPS.
func TLSURL(ctx context.Context, host string) string {
	switch p := TLSPort(ctx); p {
	case 0:
		return ""
	case 443:
		return "https://" + host
	default:
		return fmt.Sprintf("https://%s:%d", host, p)
	}
}

// RootCert is the CA certificate the HTTPS server's certificates chain to,
// for clients that do not read the keychain (NODE_EXTRA_CA_CERTS, curl --cacert).
func RootCert() string {
	return filepath.Join(dir(), "data", "pki", "authorities", "local", "root.crt")
}

// upgrade adds HTTPS to a router started by a holt that had none, by
// reloading its whole config with the TLS parts added; routes are kept.
func upgrade(ctx context.Context) error {
	if TLSPort(ctx) != 0 {
		return nil
	}
	port, err := listen(ctx)
	if err != nil {
		return err
	}
	out, err := call(ctx, http.MethodGet, "/config/", nil)
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err := json.Unmarshal(out, &cfg); err != nil {
		return err
	}
	addTLS(cfg, port)
	if cfg["storage"] == nil {
		return nil // no free HTTPS port
	}
	body, _ := json.Marshal(cfg)
	_, err = call(ctx, http.MethodPost, "/load", body)
	return err
}

// Trust adds the router's root certificate to the system trust store, with
// caddy trust; macOS asks for an administrator's password.
func Trust(ctx context.Context) error {
	if _, err := listen(ctx); errors.Is(err, router.ErrDown) {
		return fmt.Errorf("the router is not running: holt router up first")
	} else if err != nil {
		return err
	}
	bin, err := exec.LookPath("caddy")
	if err != nil {
		return ErrNoCaddy
	}
	cmd := exec.CommandContext(ctx, bin, "trust", "--address", Admin)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
	return cmd.Run()
}

// Usable: the router can bind port on every address, and nothing already
// answers on loopback there (a specific bind can sit beside a wildcard one).
func Usable(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	l.Close()
	for _, host := range []string{"127.0.0.1", "::1"} {
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 200*time.Millisecond); err == nil {
			c.Close()
			return false
		}
	}
	return true
}

// ForeignError: the router answering on the admin address was started from
// another state dir, Owner, or by an older holt that did not mark it (Owner "").
type ForeignError struct{ Owner string }

func (e ForeignError) Error() string {
	whose := "an older holt's, which only the default state dir uses"
	if e.Owner != "" {
		whose = "state dir " + e.Owner
	}
	return fmt.Sprintf("the router on %s serves %s, not %s; holt leaves its routes alone", Admin, whose, registry.StateDir())
}

func (ForeignError) Is(target error) bool { return target == router.ErrForeign }

// owner marks holt's server with the state dir whose registry its routes
// come from. The admin address is the same for every state dir, so without
// it a holt with HOLT_STATE_DIR set (a test, a second setup) would rewrite the
// routes of a router another registry owns.
func owner() string { return "holt-state:" + registry.StateDir() }

// listen returns the port holt's server listens on. Another program on the
// admin port, or a router another state dir started, is an error rather
// than something to take over.
func listen(ctx context.Context) (int, error) {
	out, err := call(ctx, http.MethodGet, "/config/apps/http/servers/"+server+"/listen", nil)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) || errors.Is(err, syscall.ECONNREFUSED) {
			return 0, router.ErrDown
		}
		return 0, err
	}
	var addrs []string
	if err := json.Unmarshal(out, &addrs); err != nil || len(addrs) == 0 {
		return 0, fmt.Errorf("something other than holt's Caddy answers on %s", Admin)
	}
	_, p, err := net.SplitHostPort(addrs[0])
	if err != nil {
		return 0, err
	}
	id := ""
	if out, err := call(ctx, http.MethodGet, "/config/apps/http/servers/"+server+"/@id", nil); err == nil {
		json.Unmarshal(out, &id)
	}
	// A router from before the mark is the default state dir's.
	if id != owner() && (id != "" || os.Getenv("HOLT_STATE_DIR") != "") {
		return 0, ForeignError{Owner: strings.TrimPrefix(id, "holt-state:")}
	}
	return strconv.Atoi(p)
}

func remove(ctx context.Context, id string) error {
	_, err := call(ctx, http.MethodDelete, "/id/"+id, nil)
	var he httpError
	if errors.As(err, &he) && he.status == http.StatusNotFound {
		return nil
	}
	return err
}

type httpError struct {
	status int
	body   string
}

func (e httpError) Error() string { return fmt.Sprintf("caddy admin: %d %s", e.status, e.body) }

func call(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+Admin+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, httpError{resp.StatusCode, string(bytes.TrimSpace(out))}
	}
	return out, nil
}

// Port is the port holt's router listens on; router.ErrDown when it is not running.
func Port(ctx context.Context) (int, error) { return listen(ctx) }
