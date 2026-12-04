package orchestrator

import (
	"fmt"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/manifest"
)

// nativeOf reads driver from each layer of service options, later layers
// winning, and returns the services that run natively.
func nativeOf(svcs []catalog.Resolved, shared map[string]bool, layers ...map[string]manifest.ServiceOpts) (map[string]bool, error) {
	drv := map[string]string{}
	for _, l := range layers {
		for name, o := range l {
			if o.Driver != "" {
				drv[name] = o.Driver
			}
		}
	}
	out := map[string]bool{}
	for name, d := range drv {
		switch d {
		case "compose":
			continue
		case "native":
		default:
			return nil, fmt.Errorf("service %s: driver %q: use compose or native", name, d)
		}
		s, err := catalog.Get(name)
		if err != nil {
			return nil, err
		}
		if s.Native.Run == "" {
			return nil, fmt.Errorf("service %s: the catalog has no native way to run it", name)
		}
		if shared[name] {
			return nil, fmt.Errorf("service %s: a shared server runs in compose; drop driver: native or isolation: shared", name)
		}
		out[name] = true
	}
	for i := range svcs {
		if out[svcs[i].Name] {
			svcs[i].Driver = "native"
		}
	}
	return out, nil
}
