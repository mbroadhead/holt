// Package router maps hostnames to instances' web ports.
package router

import (
	"context"
	"errors"
	"fmt"

	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
)

// ErrDown means the router is not running.
var ErrDown = errors.New("router is not running: run holt router up")

// ErrForeign means the running router serves another state dir's routes.
var ErrForeign = errors.New("router serves another state dir")

type Route struct {
	ID       string // stable, so upsert and remove are idempotent
	Host     string
	Upstream string // 127.0.0.1:<port>
}

type Router interface {
	Ensure(ctx context.Context) error          // start and bootstrap if needed
	Upsert(ctx context.Context, r Route) error // idempotent by r.ID
	Remove(ctx context.Context, id string) error
	Rebuild(ctx context.Context, rs []Route) error // replace every route
	URL(ctx context.Context, host string) (string, error)
}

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
		ID:       "holt-" + inst.Name + "-web",
		Host:     Host(inst),
		Upstream: fmt.Sprintf("127.0.0.1:%d", inst.Ports["web"]),
	}
}

// InstanceRoutes are an instance's routes: one per workspace member, or its web route.
func InstanceRoutes(inst *registry.Instance) []Route {
	if len(inst.Hosts) == 0 {
		return []Route{WebRoute(inst)}
	}
	var rs []Route
	for key, host := range inst.Hosts {
		rs = append(rs, Route{
			ID:       "holt-" + inst.Name + "-" + key,
			Host:     host,
			Upstream: fmt.Sprintf("127.0.0.1:%d", inst.Ports[key]),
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
