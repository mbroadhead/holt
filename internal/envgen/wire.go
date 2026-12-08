package envgen

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/registry"
)

// OutputKey is the port key of a host process's output other than its
// component's web port.
func OutputKey(member, output string) string { return member + ":" + output }

// OutputVar is the env var that tells a component's process which port to
// serve an output on: PORT_<OUTPUT>.
func OutputVar(output string) string {
	return "PORT_" + strings.ToUpper(strings.ReplaceAll(output, "-", "_"))
}

// RelayName is the container that carries a sealed scenario's containers
// to a host process of provider.
func RelayName(provider string) string { return "relay-" + provider }

// HostPort is the loopback port a wire's provider listens on, as the host
// sees it.
func HostPort(inst *registry.Instance, w registry.Wire) int {
	switch {
	case w.Service != "":
		for i, t := range inst.Compose[w.Service] {
			if t == w.Port {
				if i == 0 {
					return inst.Ports[w.Service]
				}
				return inst.Ports[fmt.Sprintf("%s-%d", w.Service, t)]
			}
		}
		return 0
	case w.Port != 0:
		return inst.Ports[w.Provider] // a compose app
	}
	if p := inst.Ports[OutputKey(w.Provider, w.Output)]; p != 0 {
		return p
	}
	return inst.Ports[w.Provider]
}

// WireValue is what a wire's consumer is given: the provider's address,
// from the host or, inContainer, from one of the instance's containers.
func WireValue(inst *registry.Instance, w registry.Wire, inContainer bool) string {
	var hp string
	switch {
	case !inContainer:
		hp = fmt.Sprintf("127.0.0.1:%d", HostPort(inst, w))
	case w.Service != "":
		hp = fmt.Sprintf("%s:%d", w.Service, w.Port)
	case w.Port != 0:
		hp = fmt.Sprintf("%s:%d", w.Provider, w.Port)
	case inst.Sealed:
		hp = fmt.Sprintf("%s:%d", RelayName(w.Provider), HostPort(inst, w))
	default:
		hp = fmt.Sprintf("host.docker.internal:%d", HostPort(inst, w))
	}
	switch w.Kind {
	case "tcp", "":
		return hp
	}
	return w.Kind + "://" + hp
}

// WireEnv is a consumer's wired needs, by env var.
func WireEnv(inst *registry.Instance, consumer string, inContainer bool) map[string]string {
	out := map[string]string{}
	for _, w := range inst.Wires {
		if w.Consumer == consumer {
			out[w.Need] = WireValue(inst, w, inContainer)
		}
	}
	return out
}

// outputPorts are the ports a member's processes serve its outputs on.
func outputPorts(inst *registry.Instance, member string) []Var {
	var out []Var
	for _, k := range slices.Sorted(maps.Keys(inst.Ports)) {
		if out2, ok := strings.CutPrefix(k, member+":"); ok {
			out = append(out, Var{OutputVar(out2), fmt.Sprint(inst.Ports[k])})
		}
	}
	return out
}
