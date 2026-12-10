package workspace

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Network is a workspace's network policy. Without it, containers reach the
// internet and each other, and publish their ports directly.
type Network struct {
	Default struct {
		Egress Egress `yaml:"egress"`
	} `yaml:"default"`
	Egress map[string]Egress `yaml:"egress"` // by member or service
	Links  []string          `yaml:"links"`  // "a -> b" or "a -> [b, c]"; omitted: every container reaches every other
	// Intercept answers a real hostname from a container: by host.
	Intercept map[string]Intercept `yaml:"intercept"`
	// CABundle false keeps a container's own trust store when intercept or
	// capture would mount holt's bundle over it.
	CABundle map[string]bool `yaml:"ca_bundle"`
	Capture  *Capture        `yaml:"capture"`
}

// Intercept is "container:port", or { to: container:port, http: true }.
type Intercept struct {
	To   string // container
	Port int
	HTTP bool // also plain http on port 80
}

func (i *Intercept) UnmarshalYAML(n *yaml.Node) error {
	to := n.Value
	if n.Kind != yaml.ScalarNode {
		var v struct {
			To   string `yaml:"to"`
			HTTP bool   `yaml:"http"`
		}
		if err := n.Decode(&v); err != nil {
			return err
		}
		to, i.HTTP = v.To, v.HTTP
	}
	name, port, ok := strings.Cut(to, ":")
	p, err := strconv.Atoi(port)
	if !ok || name == "" || err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("line %d: intercept to %q: write it as container:port", n.Line, to)
	}
	i.To, i.Port = name, p
	return nil
}

// Capture is refuse, forward, or { forward: [domains] }: what capture
// does with a connection once it has logged it.
type Capture struct {
	Forward []string // nil: refuse all; "*": forward all
}

func (c *Capture) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		switch n.Value {
		case "refuse":
		case "forward":
			c.Forward = []string{"*"}
		default:
			return fmt.Errorf("line %d: capture %q: use refuse, forward or { forward: [domains] }", n.Line, n.Value)
		}
		return nil
	}
	var v struct {
		Forward []string `yaml:"forward"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	if len(v.Forward) == 0 {
		return fmt.Errorf("line %d: capture forward needs at least one domain; refuse forwards none", n.Line)
	}
	c.Forward = v.Forward
	return nil
}

// Egress is deny, open, or { allow: [domains] }.
type Egress struct {
	Mode  string   // deny, open, allow
	Allow []string // domains; "*.example.com" also matches subdomains
}

func (e *Egress) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		if n.Value != "deny" && n.Value != "open" {
			return fmt.Errorf("line %d: egress %q: use deny, open or { allow: [domains] }", n.Line, n.Value)
		}
		e.Mode = n.Value
		return nil
	}
	var v struct {
		Allow []string `yaml:"allow"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	if len(v.Allow) == 0 {
		return fmt.Errorf("line %d: egress allow needs at least one domain", n.Line)
	}
	e.Mode, e.Allow = "allow", v.Allow
	return nil
}

var domainRE = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// Pairs parses links into (from, to) pairs.
func (nw *Network) Pairs() ([][2]string, error) {
	var out [][2]string
	for _, l := range nw.Links {
		from, to, ok := strings.Cut(l, "->")
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if !ok || from == "" || to == "" {
			return nil, fmt.Errorf("link %q: write it as a -> b or a -> [b, c]", l)
		}
		for _, t := range strings.Split(strings.Trim(to, "[]"), ",") {
			if t = strings.TrimSpace(t); t != "" {
				out = append(out, [2]string{from, t})
			}
		}
	}
	return out, nil
}

// For returns the egress of a member or service: its own, else the default
// (deny when the workspace has a network section and sets none).
func (nw *Network) For(name string) Egress {
	if e, ok := nw.Egress[name]; ok {
		return e
	}
	if nw.Default.Egress.Mode != "" {
		return nw.Default.Egress
	}
	return Egress{Mode: "deny"}
}

func (ws *Workspace) checkNetwork() error {
	nw := ws.Network
	if nw == nil {
		return nil
	}
	// Names are checked against the instance's services once its members'
	// compose files are known, in the orchestrator.
	for name, e := range nw.Egress {
		for _, d := range e.Allow {
			if !domainRE.MatchString(d) {
				return fmt.Errorf("network egress %s: %q is not a domain (example.com or *.example.com)", name, d)
			}
		}
	}
	for host := range nw.Intercept {
		if strings.HasPrefix(host, "*.") || !domainRE.MatchString(host) {
			return fmt.Errorf("network intercept: %q is not a hostname (api.example.com)", host)
		}
	}
	if nw.Capture != nil {
		if len(nw.Capture.Forward) > 0 && ws.Data.Class == "production" {
			return errors.New("network capture forward: data class production: a forwarded request carries that data to the real host; use capture: refuse")
		}
		for _, d := range nw.Capture.Forward {
			if d != "*" && !domainRE.MatchString(d) {
				return fmt.Errorf("network capture forward: %q is not a domain (example.com or *.example.com)", d)
			}
		}
	}
	if nw.Default.Egress.Mode == "allow" {
		return errors.New("network default egress: use deny or open; allow lists belong to one member")
	}
	pairs, err := nw.Pairs()
	if err != nil {
		return err
	}
	for _, p := range pairs {
		for _, end := range p {
			if m, ok := ws.Members[end]; ok && m.Compose == nil {
				return fmt.Errorf("network link %s -> %s: %s runs on the host and reaches containers through their published ports, so links are between containers only", p[0], p[1], end)
			}
		}
	}
	return nil
}
