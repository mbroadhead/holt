package compose

import (
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/egress"
	"github.com/mbroadhead/holt/internal/pki"
	"github.com/mbroadhead/holt/internal/registry"
)

// Intercept and capture. Both need the containers to trust a CA holt
// controls, so either mounts one bundle over every container's trust store:
// the public roots, the router's root for intercept, capture's own CA while
// capture is on.
const (
	interceptSvc   = "holt-intercept"
	captureSvc     = "holt-capture"
	interceptImage = "caddy:2.8.4-alpine"
	captureFile    = "FROM mitmproxy/mitmproxy:11.1.3\nRUN apt-get update -q && apt-get install -qy --no-install-recommends iptables\n"
	bundleTarget   = "/etc/ssl/certs/ca-certificates.crt" // Debian, Ubuntu, Alpine
	bundleAlias    = "/etc/ssl/cert.pem"                  // Alpine, macOS-style OpenSSL builds
	// catchAll is where iptables sends every TCP port but DNS, HTTP and HTTPS.
	catchAll = 9999
)

//go:embed capture.py
var captureAddon string

// caEnv point the common TLS stacks at the bundle, unless the service sets them.
var caEnv = []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

func trusted(nw *driver.Network) bool { return len(nw.Intercept) > 0 || nw.Capture != nil }

func bundlePath(inst *registry.Instance) string {
	return filepath.Join(registry.InstanceDir(inst.Name), "ca", "bundle.pem")
}

// interceptCerts holds a leaf per intercepted host: mounted into the front end.
func interceptCerts(inst *registry.Instance) string {
	return filepath.Join(registry.InstanceDir(inst.Name), "intercept", "certs")
}

// InterceptCADir holds intercept's CA for inst, which signs those leaves on
// the host; it is never mounted into a container.
func InterceptCADir(name string) string {
	return filepath.Join(registry.InstanceDir(name), "intercept", "ca")
}

// CaptureCADir holds capture's CA for inst; holt capture reset deletes it.
func CaptureCADir(name string) string {
	return filepath.Join(registry.InstanceDir(name), "capture", "ca")
}

// CaptureFlows is where capture saves the flows it saw, in mitmproxy's format.
func CaptureFlows(name string) string {
	return filepath.Join(registry.InstanceDir(name), "capture", "flows", "flows.mitm")
}

// netBase is the instance's own /22 of 10.128.0.0/9, which its policy
// networks take their subnets from: the block holt up recorded for it, so
// no two instances of a registry share one, else one picked by the
// project's name, as before blocks were recorded.
// shortcut: two setups (HOLT_SETUP) keep separate registries, so their
// instances can land on one block and Docker refuses the second; probe
// docker's networks if that happens.
func netBase(inst *registry.Instance) uint32 {
	if inst.Net > 0 {
		return blockBase(uint32(inst.Net - 1))
	}
	return hashBase(Project(inst))
}

func hashBase(project string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(project))
	return blockBase(h.Sum32())
}

func blockBase(n uint32) uint32 { return uint32(10)<<24 | 128<<16 + (n%registry.NetBlocks)*1024 }

func ipv4(n uint32) string {
	b := make(net.IP, 4)
	binary.BigEndian.PutUint32(b, n)
	return b.String()
}

// captureNet is container i's ingress network under capture, and capture's
// address on it: a /28 from the bottom of the instance's block, so render
// stays a function of the instance. Docker hands out the lower half;
// capture takes .14, outside that range.
func captureNet(base uint32, i int) (subnet, ipRange, ip string) {
	base += uint32(i) * 16
	return ipv4(base) + "/28", ipv4(base) + "/29", ipv4(base + 14)
}

// smallSubnets gives each policy network that has no subnet yet a /27 of the
// instance's block, from its top. Docker's own pools hold about 31
// networks on a default install, and a policy takes one per container and
// more, so a few instances would use them up. reserved is how much of the
// block's bottom capture's networks hold. A network keeps the subnet of the
// file the instance last ran from, since Compose stops the containers of one
// that moves; a new network takes none that file used, as Docker may still
// hold it. A network with more containers than a /27 holds keeps Docker's
// choice, as all do once the block is full.
func smallSubnets(inst *registry.Instance, services, networks map[string]any, reserved uint32) {
	base := netBase(inst)
	held, slot := map[uint32]bool{}, map[string]uint32{}
	for name, conf := range last(inst).Networks {
		if at, ok := slotOf(conf, base); ok {
			held[at], slot[name] = true, at
		}
	}
	members := map[string]int{}
	for _, raw := range services {
		svc, _ := raw.(map[string]any)
		switch nets := svc["networks"].(type) {
		case map[string]any:
			for n := range nets {
				members[n]++
			}
		case []string:
			for _, n := range nets {
				members[n]++
			}
		case []any:
			for _, n := range nets {
				if s, ok := n.(string); ok {
					members[s]++
				}
			}
		}
	}
	top := uint32(1024)
	for _, name := range slices.Sorted(maps.Keys(networks)) {
		conf, _ := networks[name].(map[string]any)
		if conf == nil {
			conf = map[string]any{}
		}
		if _, set := conf["ipam"]; set || members[name] > 28 { // 30 addresses, less the gateway and one to spare
			continue
		}
		at, ok := slot[name]
		if !ok || at < reserved {
			for top -= 32; held[top]; top -= 32 {
			}
			if top < reserved || top >= 1024 { // below the block: the uint wrapped
				continue // full; one named later may still have its slot
			}
			at = top
		}
		conf["ipam"] = map[string]any{"config": []any{map[string]any{"subnet": ipv4(base+at) + "/27"}}}
		networks[name] = conf
	}
}

// slotOf is where in the block at base a network's own /27 starts.
func slotOf(conf map[string]any, base uint32) (uint32, bool) {
	ipam, _ := conf["ipam"].(map[string]any)
	list, _ := ipam["config"].([]any)
	if len(list) != 1 {
		return 0, false
	}
	first, _ := list[0].(map[string]any)
	subnet, _ := first["subnet"].(string)
	ip, n, err := net.ParseCIDR(subnet)
	if err != nil || ip.To4() == nil {
		return 0, false
	}
	at := binary.BigEndian.Uint32(ip.To4()) - base // wraps far past 1024 below base
	ones, _ := n.Mask.Size()
	return at, ones == 27 && at < 1024
}

// applyTrust adds the CA bundle, the intercept front end and the capture
// container to a policy's document.
func applyTrust(doc map[string]any, inst *registry.Instance, nw *driver.Network, containers []string, links [][2]string,
	labels map[string]string, networks, configs map[string]any) error {
	if !trusted(nw) {
		return nil
	}
	services := doc["services"].(map[string]any)
	dir := registry.InstanceDir(inst.Name)
	for _, c := range containers {
		if nw.NoCABundle[c] {
			continue
		}
		svc := services[c].(map[string]any)
		for _, target := range []string{bundleTarget, bundleAlias} {
			addVolume(svc, map[string]any{"type": "bind", "source": bundlePath(inst), "target": target, "read_only": true})
		}
		env := envOf(svc)
		for _, k := range caEnv {
			if _, ok := env[k]; !ok {
				env[k] = bundleTarget
			}
		}
	}

	if len(nw.Intercept) > 0 {
		var caddyfile strings.Builder
		caddyfile.WriteString("{\n\tadmin off\n\tauto_https off\n\tpersist_config off\n}\n")
		site := func(addr, tls, to string) {
			fmt.Fprintf(&caddyfile, "%s {\n%s\tlog {\n\t\toutput file /holt/intercept.log {\n\t\t\troll_disabled\n\t\t}\n\t\tformat json\n\t}\n\treverse_proxy %s\n}\n", addr, tls, to)
		}
		aliases := map[string][]string{} // network -> intercepted hosts the front end answers to there
		for _, i := range nw.Intercept {
			to := fmt.Sprintf("http://%s:%d", i.To, i.Port)
			site("https://"+i.Host, fmt.Sprintf("\ttls /holt/certs/%s.crt /holt/certs/%s.key\n", i.Host, i.Host), to)
			if i.HTTP {
				site("http://"+i.Host, "", to)
			}
			if links == nil {
				aliases["mesh"] = append(aliases["mesh"], i.Host)
				continue
			}
			// Only where the target's callers are, so intercept never reaches past links.
			for _, l := range links {
				if l[0] == i.To || l[1] == i.To {
					aliases[linkNet(l)] = append(aliases[linkNet(l)], i.Host)
				}
			}
		}
		networks[interceptSvc] = map[string]any{"internal": true} // so it is never on compose's default network
		nets := map[string]any{interceptSvc: nil}
		for n, hosts := range aliases {
			slices.Sort(hosts)
			nets[n] = map[string]any{"aliases": slices.Compact(hosts)}
		}
		configs[interceptSvc] = map[string]any{"content": caddyfile.String()}
		services[interceptSvc] = map[string]any{
			"image":    interceptImage,
			"networks": nets,
			"command":  []string{"caddy", "run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"},
			"configs":  []any{map[string]any{"source": interceptSvc, "target": "/etc/caddy/Caddyfile"}},
			"volumes": []any{
				map[string]any{"type": "bind", "source": interceptCerts(inst), "target": "/holt/certs", "read_only": true},
				map[string]any{"type": "bind", "source": egress.Path(dir, interceptSvc), "target": "/holt/intercept.log"},
			},
			"restart": "unless-stopped",
			"labels":  with(labels, "dev.holt.service", interceptSvc),
		}
	}

	if nw.Capture != nil {
		if len(containers) > 64 {
			return fmt.Errorf("capture: %d containers; it addresses at most 64", len(containers))
		}
		type netConf struct {
			Container string `json:"container"`
			IP        string `json:"ip"`
		}
		conf := struct {
			Instance string             `json:"instance"`
			Forward  []string           `json:"forward"`
			Nets     map[string]netConf `json:"nets"`
		}{inst.Name, append([]string{}, nw.Capture.Forward...), map[string]netConf{}}
		nets := map[string]any{}
		for i, c := range containers {
			subnet, ipRange, ip := captureNet(netBase(inst), i)
			networks["ingress-"+c] = map[string]any{"internal": true, "ipam": map[string]any{
				"config": []any{map[string]any{"subnet": subnet, "ip_range": ipRange}},
			}}
			nets["ingress-"+c] = map[string]any{"ipv4_address": ip}
			conf.Nets[subnet] = netConf{c, ip}
			svc := services[c].(map[string]any)
			svc["dns"] = []string{ip} // Docker's own DNS answers the instance's names first, then asks this
			addDep(svc, captureSvc)
		}
		if len(nw.Capture.Forward) > 0 {
			nets[outside] = nil
		}
		data, err := json.Marshal(conf)
		if err != nil {
			return err
		}
		configs[captureSvc+"-addon"] = map[string]any{"content": captureAddon}
		configs[captureSvc+"-conf"] = map[string]any{"content": string(data)}
		script := fmt.Sprintf("iptables -t nat -A PREROUTING -p tcp -m multiport ! --dports 53,80,443 -j REDIRECT --to-ports %d && "+
			"exec mitmdump -q --set confdir=/holt/ca --set keep_host_header=true --set upstream_cert=false "+
			"--set connection_strategy=lazy --set save_stream_file=/holt/flows/flows.mitm "+
			"--mode reverse:http://capture.invalid@80 --mode reverse:https://capture.invalid@443 -s /holt/capture.py", catchAll)
		services[captureSvc] = map[string]any{
			"image":      "holt-capture:1",
			"build":      map[string]any{"context": ".", "dockerfile_inline": captureFile},
			"cap_add":    []string{"NET_ADMIN"}, // the redirect to the catch-all; only in this container
			"entrypoint": []string{"sh", "-c", script},
			"networks":   nets,
			"configs": []any{
				map[string]any{"source": captureSvc + "-addon", "target": "/holt/capture.py"},
				map[string]any{"source": captureSvc + "-conf", "target": "/holt/capture.json"},
			},
			"volumes": []any{
				map[string]any{"type": "bind", "source": egress.Path(dir, captureSvc), "target": "/holt/capture.log"},
				map[string]any{"type": "bind", "source": CaptureCADir(inst.Name), "target": "/holt/ca"},
				map[string]any{"type": "bind", "source": filepath.Dir(CaptureFlows(inst.Name)), "target": "/holt/flows"},
			},
			"restart": "unless-stopped",
			"labels":  with(labels, "dev.holt.service", captureSvc),
		}
	}
	return nil
}

// prepareTrust makes, on the host, the files applyTrust mounts: the bundle,
// a leaf per intercepted host signed by intercept's CA, capture's CA. Both
// CAs are the instance's own, trusted by its containers and never by the
// host. Without capture the bundle is rebuilt without its CA, so containers
// stop trusting it. It returns the services to restart, which loaded a
// certificate or CA it has since replaced.
func prepareTrust(ctx context.Context, inst *registry.Instance, nw *driver.Network) (restart []string, err error) {
	if !trusted(nw) {
		return restart, nil
	}
	roots, err := pki.SystemRoots(ctx, filepath.Join(registry.StateDir(), "ca"))
	if err != nil {
		return restart, err
	}
	// newCA adds every container that read the bundle at start (Node's
	// NODE_EXTRA_CA_CERTS, Go's cached roots) to restart, once.
	newCA := func(svc string) {
		for _, c := range append([]string{svc}, slices.Sorted(maps.Keys(nw.Egress))...) {
			if c != svc && (nw.Host[c] || nw.NoCABundle[c]) {
				continue
			}
			if !slices.Contains(restart, c) {
				restart = append(restart, c)
			}
		}
	}
	parts := [][]byte{roots}
	if len(nw.Intercept) > 0 {
		dir := InterceptCADir(inst.Name)
		caPEM, made, err := pki.InterceptCA(dir, inst.Name)
		if err != nil {
			return restart, fmt.Errorf("intercept's CA: %w", err)
		}
		if made {
			newCA(interceptSvc)
		}
		ca, key, err := pki.Load(filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key"))
		if err != nil {
			return restart, fmt.Errorf("intercept's CA: %w", err)
		}
		for _, i := range nw.Intercept {
			made, err := pki.Leaf(ca, key, i.Host, interceptCerts(inst))
			if err != nil {
				return restart, fmt.Errorf("intercept %s: %w", i.Host, err)
			}
			if made && !slices.Contains(restart, interceptSvc) {
				restart = append(restart, interceptSvc)
			}
		}
		parts = append(parts, caPEM)
	}
	if nw.Capture != nil {
		ca, made, err := pki.CaptureCA(CaptureCADir(inst.Name), inst.Name)
		if err != nil {
			return restart, fmt.Errorf("capture's CA: %w", err)
		}
		if made {
			newCA(captureSvc) // mitmproxy loads the new CA, and so do the containers
		}
		parts = append(parts, ca)
		if err := os.MkdirAll(filepath.Dir(CaptureFlows(inst.Name)), 0o700); err != nil {
			return restart, err
		}
	}
	return restart, pki.WriteBundle(bundlePath(inst), parts...)
}

// envOf is svc's environment as a map it holds, whichever form it came in.
func envOf(svc map[string]any) map[string]any {
	env := map[string]any{}
	switch old := svc["environment"].(type) {
	case map[string]any:
		env = old
	case map[string]string:
		for k, v := range old {
			env[k] = v
		}
	case []any:
		for _, kv := range old {
			if s, ok := kv.(string); ok {
				k, v, _ := strings.Cut(s, "=")
				env[k] = v
			}
		}
	}
	svc["environment"] = env
	return env
}

func addVolume(svc map[string]any, v map[string]any) {
	var vols []any
	switch old := svc["volumes"].(type) {
	case []any:
		vols = old
	case []string:
		for _, s := range old {
			vols = append(vols, s)
		}
	}
	svc["volumes"] = append(vols, v)
}

// addDep makes svc start after name.
func addDep(svc map[string]any, name string) {
	deps := map[string]any{}
	switch old := svc["depends_on"].(type) {
	case map[string]any:
		deps = old
	case map[string]map[string]string:
		for k, v := range old {
			deps[k] = v
		}
	case []any:
		for _, d := range old {
			if s, ok := d.(string); ok {
				deps[s] = map[string]any{"condition": "service_started"}
			}
		}
	}
	deps[name] = map[string]any{"condition": "service_started"}
	svc["depends_on"] = deps
}
