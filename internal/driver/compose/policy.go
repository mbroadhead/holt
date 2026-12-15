package compose

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/egress"
	"github.com/mbroadhead/holt/internal/registry"
)

// Network layout under a policy. Docker cannot publish a port from a
// container that is only on internal networks, and an internal network is
// what cuts a container off from the internet, so:
//
//   - every container is only on internal networks;
//   - gw-<c>, a container on <c>'s own ingress network and the pub network,
//     which only gateways and relays join, publishes each of <c>'s ports to
//     127.0.0.1, one socat each;
//   - containers reach each other over one internal mesh, or, with links,
//     over one internal network per linked pair;
//   - open egress adds the outside network; an allow list adds an internal
//     network shared with proxy-<c>, a tinyproxy that only connects to the
//     listed domains, and points HTTP(S)_PROXY at it;
//   - a host member with an allow list gets the same proxy, published to
//     127.0.0.1, which the member is told to use but is not made to.
const (
	outside           = "outside"
	pub               = "pub" // gateways and relays only; not internal, so they can publish and reach the host
	proxyPort         = 8888
	gatewayDockerfile = "FROM alpine:3.20\nRUN apk add --no-cache socat\n"
	proxyDockerfile   = "FROM alpine:3.20\nRUN apk add --no-cache tinyproxy\n"
	proxyLog          = "/var/log/holt/proxy.log"
)

// gate is one port a gateway publishes: host on 127.0.0.1 to target in the container.
type gate struct {
	host, target int
	udp          bool
}

// forward is the socat that carries g to container c.
func (g gate) forward(c string) string {
	if g.udp {
		return fmt.Sprintf("socat UDP4-RECVFROM:%d,fork,reuseaddr UDP4:%s:%d", g.host, c, g.target)
	}
	return fmt.Sprintf("socat TCP-LISTEN:%d,fork,reuseaddr TCP:%s:%d", g.host, c, g.target)
}

// supervise is the gateway's shell command. One forwarder is exec'd, so socat
// is pid 1 and stops on the first signal. Several run in the background: the
// gateway exits when any one does, and restart brings all back, rather than
// run on with a port dead. busybox's wait -n misses a child killed from
// outside, so the shell polls; pid 1 ignores SIGTERM unless trapped.
func supervise(forwards []string) string {
	if len(forwards) == 1 {
		return "exec " + forwards[0]
	}
	var b strings.Builder
	var pids, alive []string
	for i, f := range forwards {
		fmt.Fprintf(&b, "%s & p%d=$!; ", f, i)
		pids = append(pids, fmt.Sprintf("$p%d", i))
		alive = append(alive, fmt.Sprintf("kill -0 $p%d 2>/dev/null", i))
	}
	fmt.Fprintf(&b, "trap 'kill %s; exit 0' TERM INT; while %s; do sleep 1; done; exit 1",
		strings.Join(pids, " "), strings.Join(alive, " && "))
	return b.String()
}

func applyPolicy(doc map[string]any, inst *registry.Instance, nw *driver.Network, ports map[string][]gate, labels map[string]string) error {
	services := doc["services"].(map[string]any)
	networks := map[string]any{outside: map[string]any{}}
	internal := func(name string) string {
		networks[name] = map[string]any{"internal": true}
		return name
	}
	own := func(name string) string {
		networks[name] = map[string]any{}
		return name
	}
	configs := map[string]any{}
	containers := make([]string, 0, len(ports))
	for c := range ports {
		containers = append(containers, c)
	}
	sort.Strings(containers)
	links := slices.Clone(nw.Links)
	relays := slices.Sorted(maps.Keys(nw.Relays))
	for _, p := range relays {
		for _, c := range nw.Relays[p].Consumers {
			links = append(links, [2]string{c, "relay-" + p})
		}
	}
	if nw.Links == nil && len(relays) > 0 {
		// Every container is on the mesh; a relay joins it too.
		links = nil
	}

	for _, c := range containers {
		svc := services[c].(map[string]any)
		delete(svc, "ports")
		// Read before the networks below replace the compose file's. Its bare name
		// within its component (scope.go adds it) keeps to the rules for nw.Alias below.
		declared := slices.DeleteFunc(declaredAliases(svc), func(a string) bool { return a == nw.Alias[c] })
		nets := []string{internal("ingress-" + c)}
		if nw.Links == nil {
			nets = append(nets, internal("mesh"))
		}
		aliased := map[string]bool{} // networks where c answers to its name in its component's compose files
		if nw.Alias[c] != "" {
			// Its own ingress network, so it reaches itself by that name even with no sibling.
			aliased["ingress-"+c] = true
		}
		for _, l := range links {
			if l[0] == c || l[1] == c {
				nets = append(nets, internal(linkNet(l)))
				if nw.Alias[l[0]] != "" && nw.Alias[l[1]] != "" && component(l[0]) == component(l[1]) {
					aliased[linkNet(l)] = true
				}
			}
		}
		e := nw.Egress[c]
		if nw.Capture != nil {
			e = driver.Egress{Mode: "deny"} // capture answers every name, and decides what goes out
		}
		switch e.Mode {
		case "open":
			nets = append(nets, outside)
		case "allow":
			nets = append(nets, internal("egress-"+c))
			env := envOf(svc)
			direct := slices.Clone(containers)
			for _, i := range nw.Intercept {
				direct = append(direct, i.Host) // the front end answers it inside; the proxy would refuse it
			}
			for k, v := range proxyEnv(fmt.Sprintf("http://proxy-%s:%d", c, proxyPort), direct) {
				env[k] = v
			}
			services["proxy-"+c] = proxy(inst, c, e.Allow, []string{outside, "egress-" + c}, nil, labels, configs)
		}
		sort.Strings(nets)
		nets = dedupe(nets)
		if len(aliased) == 0 && len(declared) == 0 {
			svc["networks"] = nets
		} else {
			nm := map[string]any{}
			for _, n := range nets {
				var names []string
				if aliased[n] {
					names = append(names, nw.Alias[c])
				}
				// Never on a network that leaves Docker or reaches the proxy: an alias
				// such as a mocked real host must not shadow that host on the way out.
				if n != outside && n != "egress-"+c {
					names = append(names, declared...)
				}
				nm[n] = nil
				slices.Sort(names)
				if names = slices.Compact(names); len(names) > 0 {
					nm[n] = map[string]any{"aliases": names}
				}
			}
			svc["networks"] = nm
		}

		if len(ports[c]) == 0 {
			continue // publishes nothing, so no gateway
		}
		var published, forwards []string
		for _, g := range ports[c] {
			proto := ""
			if g.udp {
				proto = "/udp"
			}
			published = append(published, fmt.Sprintf("127.0.0.1:%d:%d%s", g.host, g.host, proto))
			forwards = append(forwards, g.forward(c))
		}
		// $$: compose interpolates $ in the file, and the shell needs its own.
		command := []string{"sh", "-c", strings.ReplaceAll(supervise(forwards), "$", "$$")}
		services["gw-"+c] = map[string]any{
			"image": "holt-gateway:1",
			"build": map[string]any{"context": ".", "dockerfile_inline": gatewayDockerfile},
			// Published from pub, which only gateways and relays join: on
			// outside, an open container could reach c through it, links or no links.
			"networks": []string{own(pub), "ingress-" + c},
			"ports":    published,
			"command":  command,
			"restart":  "unless-stopped",
			"labels":   with(labels, "dev.holt.service", "gw-"+c),
		}
	}

	for _, p := range relays {
		r := nw.Relays[p]
		nets := []string{own(pub)} // not outside: only its consumers reach it
		if links == nil {
			nets = append(nets, internal("mesh"))
		}
		for _, l := range links {
			if l[1] == "relay-"+p {
				nets = append(nets, internal(linkNet(l)))
			}
		}
		sort.Strings(nets)
		fwd := fmt.Sprintf("exec socat TCP-LISTEN:%d,fork,reuseaddr TCP:host.docker.internal:%d", r.Port, r.Port)
		services["relay-"+p] = map[string]any{
			"image":       "holt-gateway:1",
			"build":       map[string]any{"context": ".", "dockerfile_inline": gatewayDockerfile},
			"networks":    dedupe(nets),
			"command":     []string{"sh", "-c", fwd},
			"restart":     "unless-stopped",
			"extra_hosts": []string{"host.docker.internal:host-gateway"},
			"labels":      with(labels, "dev.holt.service", "relay-"+p),
		}
	}

	hosts := make([]string, 0, len(nw.Host))
	for m := range nw.Host {
		hosts = append(hosts, m)
	}
	sort.Strings(hosts)
	for _, m := range hosts {
		if e := nw.Egress[m]; e.Mode == "allow" {
			published := []string{fmt.Sprintf("127.0.0.1:%d:%d", inst.Ports[driver.ProxyKey(m)], proxyPort)}
			services["proxy-"+m] = proxy(inst, m, e.Allow, []string{outside}, published, labels, configs)
		}
	}
	if err := applyTrust(doc, inst, nw, containers, links, labels, networks, configs); err != nil {
		return err
	}
	reserved := uint32(0)
	if nw.Capture != nil {
		reserved = uint32(len(containers)) * 16
	}
	smallSubnets(inst, services, networks, reserved)
	doc["networks"] = networks
	if len(configs) > 0 {
		doc["configs"] = configs
	}
	return nil
}

// proxy is a tinyproxy that only opens connections to allow, and logs each
// request to the file egress.Prepare made for owner.
func proxy(inst *registry.Instance, owner string, allow, nets, published []string, labels map[string]string, configs map[string]any) map[string]any {
	conf, filter := "proxy-"+owner+"-conf", "proxy-"+owner+"-filter"
	configs[conf] = map[string]any{"content": fmt.Sprintf(
		"User nobody\nGroup nobody\nPort %d\nListen 0.0.0.0\nTimeout 600\nLogLevel Info\nLogFile \"%s\"\n"+
			"FilterType ere\nFilterDefaultDeny Yes\nFilter \"/etc/tinyproxy/filter\"\nConnectPort 443\n", proxyPort, proxyLog)}
	configs[filter] = map[string]any{"content": Filter(allow)}
	svc := map[string]any{
		"image":    "holt-proxy:1",
		"build":    map[string]any{"context": ".", "dockerfile_inline": proxyDockerfile},
		"networks": nets,
		"command":  []string{"tinyproxy", "-d", "-c", "/etc/tinyproxy/tinyproxy.conf"},
		"configs": []any{
			map[string]any{"source": conf, "target": "/etc/tinyproxy/tinyproxy.conf"},
			map[string]any{"source": filter, "target": "/etc/tinyproxy/filter"},
		},
		"volumes": []any{map[string]any{"type": "bind", "source": egress.Path(registry.InstanceDir(inst.Name), owner), "target": proxyLog}},
		"labels":  with(labels, "dev.holt.service", "proxy-"+owner),
	}
	if published != nil {
		svc["ports"] = published
	}
	return svc
}

// Filter is tinyproxy's allow list: one anchored regexp per domain;
// *.example.com also matches example.com.
func Filter(allow []string) string {
	var b strings.Builder
	for _, d := range allow {
		if rest, ok := strings.CutPrefix(d, "*."); ok {
			fmt.Fprintf(&b, "^(.+\\.)?%s$\n", regexp.QuoteMeta(rest))
		} else {
			fmt.Fprintf(&b, "^%s$\n", regexp.QuoteMeta(d))
		}
	}
	return b.String()
}

func proxyEnv(url string, containers []string) map[string]string {
	none := strings.Join(append([]string{"localhost", "127.0.0.1"}, containers...), ",")
	return map[string]string{
		"HTTP_PROXY": url, "HTTPS_PROXY": url, "http_proxy": url, "https_proxy": url,
		"NO_PROXY": none, "no_proxy": none,
	}
}

// component is the scenario component a container belongs to: the part of
// its name before "--"; "" for a container of no component.
func component(c string) string {
	comp, _, ok := strings.Cut(c, "--")
	if !ok {
		return ""
	}
	return comp
}

func linkNet(l [2]string) string {
	a, b := l[0], l[1]
	if b < a {
		a, b = b, a
	}
	return "link-" + a + "--" + b
}

func with(labels map[string]string, k, v string) map[string]string {
	out := maps.Clone(labels)
	out[k] = v
	return out
}

// declaredAliases are the aliases svc's compose file gives it, on any of its
// networks, sorted and without repeats.
func declaredAliases(svc map[string]any) []string {
	nets, _ := svc["networks"].(map[string]any) // a list form has no aliases
	var out []string
	for _, v := range nets {
		opts, _ := v.(map[string]any)
		switch as := opts["aliases"].(type) {
		case []any:
			for _, a := range as {
				if s, ok := a.(string); ok && s != "" {
					out = append(out, s)
				}
			}
		case []string:
			out = append(out, as...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func dedupe(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}
