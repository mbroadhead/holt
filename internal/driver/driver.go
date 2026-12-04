// Package driver is the interface every service backend implements.
package driver

import (
	"context"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/registry"
)

type Driver interface {
	Name() string
	Up(ctx context.Context, inst *registry.Instance, svcs []catalog.Resolved, apps []App) error
	Down(ctx context.Context, inst *registry.Instance) error
	Destroy(ctx context.Context, inst *registry.Instance) error
	Status(ctx context.Context, inst *registry.Instance) ([]ServiceStatus, error)
	// Instances names every instance this driver holds resources for.
	Instances(ctx context.Context) ([]string, error)
}

// App is a workspace member the driver builds from its checkout and runs.
type App struct {
	Name       string
	Context    string // absolute build context
	Dockerfile string // relative to Context; empty means Dockerfile
	Port       int    // container port
	Env        map[string]string
}

type ServiceStatus struct {
	Service string `json:"service"`
	State   string `json:"state"`  // running, exited, ...
	Health  string `json:"health"` // healthy, starting, unhealthy, or empty
}

// Cloner copies databases between instances. A driver that cannot leaves it out.
type Cloner interface {
	// CloneDatabases copies every database on from's postgres that to does not
	// have yet, and returns the names it copied.
	CloneDatabases(ctx context.Context, from, to *registry.Instance) ([]string, error)
}
