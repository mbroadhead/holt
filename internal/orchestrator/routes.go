package orchestrator

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/router"
)

// routeKeys resolves plan's routes: entries to the port keys they go to, by
// hostname label: a service's first listed port is labeled with the
// service's name, the rest <service>-<port>. published is the compose
// files' services and the container ports each publishes.
func routeKeys(plan Plan, published map[string][]int) (map[string]string, error) {
	if len(plan.Routes) == 0 {
		return nil, nil
	}
	// Each service's container ports, and the port key each has.
	keyOf := map[string]map[int]string{}
	for svc, targets := range published {
		keyOf[svc] = map[int]string{}
		for i, t := range targets {
			if _, ok := keyOf[svc][t]; !ok { // again: the same port over udp
				keyOf[svc][t] = driver.PortKey(svc, i, t)
			}
		}
	}
	for _, s := range plan.Services {
		if _, ok := keyOf[s.Name]; ok {
			continue // a compose_files service of that name publishes these
		}
		keyOf[s.Name] = map[int]string{}
		if s.Compose.ContainerPort != 0 {
			keyOf[s.Name][s.Compose.ContainerPort] = s.Name
		}
		if plan.Shared[s.Name] {
			continue // a shared server publishes its main port only
		}
		for n, p := range s.Compose.ExtraPorts {
			keyOf[s.Name][p] = catalog.ExtraKey(s.Name, n)
		}
	}
	webKeys := map[string]string{} // port key -> the member whose web it is
	for m, k := range plan.MemberWeb {
		webKeys[k] = m
	}
	if plan.WebPort != "" {
		webKeys[plan.WebPort] = "this checkout"
	}
	defined, all := manifest.ComposeDefines(plan.ComposeFiles)
	out := map[string]string{}
	for _, svc := range slices.Sorted(maps.Keys(plan.Routes)) {
		if !routeNameRE.MatchString(svc) {
			return nil, fmt.Errorf("routes: %s is no hostname label: use lowercase letters, digits and dashes (a compose service named so)", svc)
		}
		have, ok := keyOf[svc]
		if !ok && slices.Contains(defined, svc) {
			warn("routes: %s runs in no compose profile that is on, so it gets no route", svc)
			continue
		}
		if !ok && !all {
			warn("routes: no compose service named %s runs, so it gets no route: its profile is off, or the name is wrong", svc)
			continue
		}
		if !ok {
			return nil, fmt.Errorf("routes: no compose or catalog service named %s (there are: %s)", svc, or(strings.Join(slices.Sorted(maps.Keys(keyOf)), ", "), "none"))
		}
		for i, port := range plan.Routes[svc] {
			key, ok := have[port]
			if !ok {
				if len(have) == 0 {
					return nil, fmt.Errorf("routes: %s publishes no port; add one to its ports:", svc)
				}
				return nil, fmt.Errorf("routes: %s publishes container port %s, not %d", svc, joinPorts(have), port)
			}
			if m := webKeys[key]; m != "" {
				return nil, fmt.Errorf("routes: %s:%d is the web_port of %s, which is routed already", svc, port, m)
			}
			label := svc
			if i > 0 {
				label = fmt.Sprintf("%s-%d", svc, port)
			}
			if _, clash := plan.Members[label]; clash {
				return nil, fmt.Errorf("routes: %s would get the hostname of member %s; rename the service", label, label)
			}
			if _, clash := out[label]; clash {
				return nil, fmt.Errorf("routes: two routes would be named %s", label)
			}
			out[label] = key
		}
	}
	return out, nil
}

// routeNameRE is one DNS label: a route's name is its host's first.
var routeNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func joinPorts(have map[int]string) string {
	var s []string
	for _, p := range slices.Sorted(maps.Keys(have)) {
		s = append(s, fmt.Sprint(p))
	}
	if len(s) > 1 {
		return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
	}
	return s[0]
}

// hostClash refuses a routes: hostname of cur's that another instance that
// is up routes too, or one of cur's hostnames another's routes: entry has,
// as a single project's mailpit.myapp.localhost is also the host of its
// worktree on branch mailpit: the router would serve whichever came up last.
// Hosts no routes: entry made are left as they were.
func hostClash(r *registry.Registry, cur *registry.Instance) error {
	all, routed := hostsOf(cur)
	for _, name := range slices.Sorted(maps.Keys(r.Instances)) {
		other := r.Instances[name]
		// Not only up: one whose first up is still starting has no state yet.
		if name == cur.Name || other.State == "down" {
			continue
		}
		oAll, oRouted := hostsOf(other)
		for h := range all {
			if routed[h] && oAll[h] || oRouted[h] {
				return fmt.Errorf("%s would route to both %s and %s, which is not down: a routes: entry clashes with a branch; rename the route's service, or the branch", h, cur.Name, name)
			}
		}
	}
	return nil
}

// hostsOf is every hostname an instance routes, and those its routes: make.
func hostsOf(inst *registry.Instance) (all, routed map[string]bool) {
	all, routed = map[string]bool{}, map[string]bool{}
	for _, rt := range router.InstanceRoutes(inst) {
		all[rt.Host] = true
	}
	for label := range inst.Routes {
		routed[router.RouteHost(inst, label)] = true
	}
	return all, routed
}

// unrouteStale removes the router's routes: entries of inst that its
// routes: no longer name, whenever an up dropped them: from the router's own
// list, so one a failed up left behind goes on the next.
func (o Orchestrator) unrouteStale(ctx context.Context, inst *registry.Instance) {
	ids, err := o.Router.IDs(ctx)
	if err != nil {
		warn("routes of %s no longer named not checked: %v", inst.Name, err)
		return
	}
	prefix := router.RoutePrefix(inst)
	for _, id := range ids {
		label, ok := strings.CutPrefix(id, prefix)
		if _, kept := inst.Routes[label]; !ok || kept {
			continue
		}
		if err := o.Router.Remove(ctx, id); err != nil {
			warn("route %s, no longer in routes:, not removed: %v", label, err)
		}
	}
}

// probeRoutes warns of each route whose port does not answer HTTP, as a
// routes: entry naming an SMTP or database port would not: its route would
// only ever return 502. A warning, since an app may be slow to answer first.
func probeRoutes(inst *registry.Instance) {
	client := http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	labels := slices.Sorted(maps.Keys(inst.Routes))
	errs := make([]error, len(labels))
	var wg sync.WaitGroup
	for i, label := range labels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			url := fmt.Sprintf("http://127.0.0.1:%d/", inst.Ports[inst.Routes[label]])
			for deadline := time.Now().Add(routeProbeFor); ; time.Sleep(250 * time.Millisecond) {
				resp, err := client.Get(url)
				if err == nil {
					resp.Body.Close()
					return
				}
				// Something answered, and not in HTTP: waiting will not change that.
				if strings.Contains(err.Error(), "malformed HTTP") || time.Now().After(deadline) {
					errs[i] = fmt.Errorf("routes: %s did not answer HTTP on %s (%v); its route will return 502", label, url, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			warn("%v", err)
		}
	}
}

// routeProbeFor is how long probeRoutes waits for a route's port to answer.
var routeProbeFor = 5 * time.Second
