package workspace

import (
	"errors"
	"fmt"
	"regexp"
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
	known := func(name string) bool {
		_, m := ws.Members[name]
		_, s := ws.Services[name]
		return m || s
	}
	for name, e := range nw.Egress {
		if !known(name) {
			return fmt.Errorf("network egress: no member or service %q", name)
		}
		for _, d := range e.Allow {
			if !domainRE.MatchString(d) {
				return fmt.Errorf("network egress %s: %q is not a domain (example.com or *.example.com)", name, d)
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
			if !known(end) {
				return fmt.Errorf("network link %s -> %s: no member or service %q", p[0], p[1], end)
			}
			if m, ok := ws.Members[end]; ok && m.Compose == nil {
				return fmt.Errorf("network link %s -> %s: %s runs on the host and reaches containers through their published ports, so links are between containers only", p[0], p[1], end)
			}
		}
	}
	return nil
}
