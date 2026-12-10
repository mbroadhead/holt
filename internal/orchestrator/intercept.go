package orchestrator

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/workspace"
)

// networkExtras resolves a network section's intercept, ca_bundle and
// capture into nw, and says what they do in policy. known reports whether
// a name is a container of the instance.
func networkExtras(src *workspace.Network, nw *driver.Network, known func(string) bool, policy map[string]string) error {
	for _, host := range slices.Sorted(maps.Keys(src.Intercept)) {
		i := src.Intercept[host]
		if !known(i.To) || nw.Host[i.To] {
			return fmt.Errorf("network intercept %s: no container %q; intercept forwards to a container of the instance", host, i.To)
		}
		for _, c := range slices.Sorted(maps.Keys(nw.Egress)) {
			e := nw.Egress[c]
			if e.Mode == "allow" && !nw.Host[c] && reaches(nw, c, i.To) && slices.ContainsFunc(e.Allow, func(d string) bool { return matches(d, host) }) {
				return fmt.Errorf("network intercept %s: egress of %s also allows it; holt will not pick one, so drop one", host, c)
			}
		}
		nw.Intercept = append(nw.Intercept, driver.Intercept{Host: host, To: i.To, Port: i.Port, HTTP: i.HTTP})
		text := fmt.Sprintf("-> %s:%d (https", i.To, i.Port)
		if i.HTTP {
			text += ", http"
		}
		policy["intercept "+host] = text + ")"
	}
	for _, c := range slices.Sorted(maps.Keys(src.CABundle)) {
		if !known(c) {
			return fmt.Errorf("network ca_bundle: no container %q", c)
		}
		if !src.CABundle[c] {
			if nw.NoCABundle == nil {
				nw.NoCABundle = map[string]bool{}
			}
			nw.NoCABundle[c] = true
		}
	}
	if src.Capture != nil {
		nw.Capture = &driver.Capture{Forward: src.Capture.Forward}
		policy["capture"] = captureText(nw.Capture)
		capturedEgress(nw, policy)
	}
	return nil
}

// capturedEgress says, for each container, that capture overrides its
// egress: the compose driver makes it deny and sends its lookups to capture.
func capturedEgress(nw *driver.Network, policy map[string]string) {
	for c := range nw.Egress {
		if !nw.Host[c] {
			policy[c] = "egress deny under capture (enforced)"
		}
	}
}

func captureText(c *driver.Capture) string {
	switch {
	case len(c.Forward) == 0:
		return "refuse: log every lookup and connection, send nothing out (every container's egress: deny)"
	case slices.Equal(c.Forward, []string{"*"}):
		return "forward: log, then send everything to the real host"
	}
	return "forward " + strings.Join(c.Forward, ", ") + ", refuse the rest"
}

// reaches reports whether container c can reach container t.
func reaches(nw *driver.Network, c, t string) bool {
	if nw.Links == nil {
		return true
	}
	return slices.Contains(nw.Links, [2]string{c, t}) || slices.Contains(nw.Links, [2]string{t, c})
}

// matches reports whether an allow-list domain covers host;
// *.example.com also covers example.com, as the proxy's filter does.
func matches(domain, host string) bool {
	if rest, ok := strings.CutPrefix(domain, "*."); ok {
		return host == rest || strings.HasSuffix(host, "."+rest)
	}
	return host == domain
}

// captureRun is holt up --capture: this run captures, refusing what the
// config does not forward, whatever its network section says.
func (p *Plan) captureRun() error {
	if len(p.Native) > 0 || len(p.Shared) > 0 {
		return fmt.Errorf("holt up --capture: needs every service in this instance's own containers (no driver: native, no isolation: shared)")
	}
	if p.Network == nil {
		p.Network = &driver.Network{Egress: map[string]driver.Egress{}, Host: map[string]bool{}}
	}
	if p.Network.Capture == nil {
		p.Network.Capture = &driver.Capture{}
	}
	if p.Policy == nil {
		p.Policy = map[string]string{}
	}
	p.Policy["capture"] = captureText(p.Network.Capture) + " [holt up --capture]"
	capturedEgress(p.Network, p.Policy)
	return nil
}
