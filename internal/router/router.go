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

// Host is <project>.localhost for the main checkout and
// <branch>.<project>.localhost for a worktree.
func Host(inst *registry.Instance) string {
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

// Routes are the web routes of every instance that is up: the registry, not
// the router, is the source of truth.
func Routes(reg *registry.Registry) []Route {
	var rs []Route
	for _, inst := range reg.Instances {
		if inst.State == "up" {
			rs = append(rs, WebRoute(inst))
		}
	}
	return rs
}
