package egress

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Host is what capture saw of one hostname.
type Host struct {
	Host        string    `json:"host"`
	Ports       []int     `json:"ports"`
	Containers  []string  `json:"containers"`
	Lookups     int       `json:"lookups"`
	Connections int       `json:"connections"`
	First       time.Time `json:"first"`
	Last        time.Time `json:"last"`
	Samples     []string  `json:"samples,omitempty"` // "POST /v1/charges", at most three
	HTTP        bool      `json:"http"`              // capture saw requests, so a mock can stand in
}

// Unknown stands for the host of a connection no recent lookup named.
const Unknown = "(unknown)"

// Report groups capture's records by host, most connections first.
func Report(rs []Record) []Host {
	by := map[string]*Host{}
	for _, r := range rs {
		if r.Container == Capture || r.Container == Intercept || r.Host == "" && r.Method == "DNS" {
			continue
		}
		if r.Host == "" {
			r.Host = Unknown // a connection no lookup named
		}
		h := by[r.Host]
		if h == nil {
			h = &Host{Host: r.Host, First: r.Time}
			by[r.Host] = h
		}
		h.Last = r.Time
		if r.Container != "" && !slices.Contains(h.Containers, r.Container) {
			h.Containers = append(h.Containers, r.Container)
		}
		if r.Method == "DNS" {
			h.Lookups++
			continue
		}
		h.Connections++
		if !slices.Contains(h.Ports, r.Port) {
			h.Ports = append(h.Ports, r.Port)
		}
		if r.Path != "" {
			h.HTTP = true
			if s := r.Method + " " + r.Path; len(h.Samples) < 3 && !slices.Contains(h.Samples, s) {
				h.Samples = append(h.Samples, s)
			}
		}
	}
	out := make([]Host, 0, len(by))
	for _, h := range by {
		slices.Sort(h.Ports)
		slices.Sort(h.Containers)
		out = append(out, *h)
	}
	slices.SortFunc(out, func(a, b Host) int {
		if a.Connections != b.Connections {
			return b.Connections - a.Connections
		}
		return strings.Compare(a.Host, b.Host)
	})
	return out
}

// Suggest is a network section to start from: hosts capture saw requests
// for become intercept entries to point at a mock, the rest allow-list
// entries of the containers that reached them. A draft to edit.
func Suggest(hosts []Host) string {
	var b strings.Builder
	b.WriteString("# Drafted by holt capture suggest from what capture saw. Edit before use:\n")
	b.WriteString("# every host here was reached on the paths exercised, nothing more.\n")
	b.WriteString("network:\n  default: { egress: deny }\n")
	var mocks []Host
	allow := map[string][]string{} // container -> hosts
	notes := map[string][]string{}
	for _, h := range hosts {
		if h.Host == Unknown {
			fmt.Fprintf(&b, "# Not in the draft: %s that no lookup named (an address written into the app, or a lookup more than 10 minutes old).\n", seen(h))
			continue
		}
		if h.HTTP {
			mocks = append(mocks, h)
			continue
		}
		for _, c := range h.Containers {
			allow[c] = append(allow[c], h.Host)
			notes[c] = append(notes[c], fmt.Sprintf("%s: %s", h.Host, seen(h)))
		}
	}
	if len(mocks) > 0 {
		b.WriteString("  intercept:\n")
		for _, h := range mocks {
			fmt.Fprintf(&b, "    %s: TODO-mock:8080   # %s", h.Host, seen(h))
			if len(h.Samples) > 0 {
				fmt.Fprintf(&b, ": %s", strings.Join(h.Samples, ", "))
			}
			b.WriteString("\n")
		}
	}
	if len(allow) > 0 {
		b.WriteString("  egress:\n")
		for _, c := range slices.Sorted(maps.Keys(allow)) {
			fmt.Fprintf(&b, "    # decide for each: allow, or intercept with a mock. %s\n", strings.Join(notes[c], "; "))
			fmt.Fprintf(&b, "    %s: { allow: [%s] }\n", c, strings.Join(allow[c], ", "))
		}
	}
	return b.String()
}

func seen(h Host) string {
	from := strings.Join(h.Containers, ", ")
	if h.Connections == 0 {
		return fmt.Sprintf("%d lookups from %s, no connection", h.Lookups, from)
	}
	ports := make([]string, len(h.Ports))
	for i, p := range h.Ports {
		ports[i] = fmt.Sprint(p)
	}
	return fmt.Sprintf("%d connections from %s, port %s", h.Connections, from, strings.Join(ports, ", "))
}
