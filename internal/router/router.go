// Package router maps hostnames to instances' web ports.
package router

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
)

// ErrDown means the router is not running.
var ErrDown = errors.New("router is not running: run holt router up")

// Off: HOLT_ROUTER=off, or a named setup without HOLT_ROUTER=on, so holt
// neither starts a router nor routes through one, and apps are reached at
// localhost:<port>. A setup is off by default: the default setup's router
// holds port 80 and localhost:2019.
func Off() bool {
	v := os.Getenv("HOLT_ROUTER")
	return v == "off" || registry.Setup() != "" && v != "on"
}

// ErrForeign means the running router serves another state dir's routes.
var ErrForeign = errors.New("router serves another state dir")

type Route struct {
	ID       string // stable, so upsert and remove are idempotent
	Host     string
	Upstream string // 127.0.0.1:<port>
	// Subdomains sends every <label>.<Host> there too, where no other
	// route names that host.
	Subdomains bool
}

type Router interface {
	Ensure(ctx context.Context) error          // start and bootstrap if needed
	Upsert(ctx context.Context, r Route) error // idempotent by r.ID
	Remove(ctx context.Context, id string) error
	Rebuild(ctx context.Context, rs []Route) error // replace every route
	URL(ctx context.Context, host string) (string, error)
	IDs(ctx context.Context) ([]string, error) // every route's ID
}

// RoutePrefix starts the ID of each of inst's routes: entries; instance
// names hold no dot, so no other instance's IDs start with it.
func RoutePrefix(inst *registry.Instance) string { return "holt-route." + inst.Name + "." }

// Host is the hostname of the checkout holt up ran in: its workspace member's,
// else <project>.localhost for the main checkout and
// <branch>.<project>.localhost for a worktree.
func Host(inst *registry.Instance) string {
	if h := inst.Hosts[inst.Self()]; h != "" {
		return h
	}
	if inst.Main {
		return inst.Project + ".localhost"
	}
	return gitwt.Slug(inst.Branch) + "." + inst.Project + ".localhost"
}

// WebRoute is an instance's web route.
func WebRoute(inst *registry.Instance) Route {
	return Route{
		ID:         "holt-" + inst.Name + "-web",
		Host:       Host(inst),
		Upstream:   fmt.Sprintf("127.0.0.1:%d", inst.Ports["web"]),
		Subdomains: inst.Subdomains["web"],
	}
}

// LocalURL is the URL of the route to host without a router: its upstream
// port on localhost; "" when the instance routes nothing to host.
func LocalURL(inst *registry.Instance, host string) string {
	for _, r := range InstanceRoutes(inst) {
		if r.Host == host {
			return "http://localhost" + r.Upstream[strings.LastIndex(r.Upstream, ":"):]
		}
	}
	return ""
}

// RouteHost is the hostname of a routes: entry: beside the members' hosts in
// a workspace, under the checkout's in a single project.
func RouteHost(inst *registry.Instance, label string) string {
	switch {
	case inst.Workspace == "":
		return label + "." + Host(inst)
	case inst.Label == "":
		return label + "." + inst.Workspace + ".localhost"
	}
	return label + "." + inst.Label + "." + inst.Workspace + ".localhost"
}

// InstanceRoutes are an instance's routes: one per workspace member, or its
// web route, then one per routes: entry.
func InstanceRoutes(inst *registry.Instance) []Route {
	var rs []Route
	if len(inst.Hosts) == 0 {
		rs = append(rs, WebRoute(inst))
	}
	for label, key := range inst.Routes {
		rs = append(rs, Route{
			ID:       RoutePrefix(inst) + label,
			Host:     RouteHost(inst, label),
			Upstream: fmt.Sprintf("127.0.0.1:%d", inst.Ports[key]),
		})
	}
	for key, host := range inst.Hosts {
		rs = append(rs, Route{
			ID:         "holt-" + inst.Name + "-" + key,
			Host:       host,
			Upstream:   fmt.Sprintf("127.0.0.1:%d", inst.Ports[key]),
			Subdomains: inst.Subdomains[key],
		})
	}
	return rs
}

// Routes are the routes of every instance that is up: the registry, not the
// router, is the source of truth.
func Routes(reg *registry.Registry) []Route {
	var rs []Route
	for _, inst := range reg.Instances {
		if inst.State == "up" {
			rs = append(rs, InstanceRoutes(inst)...)
		}
	}
	return rs
}
