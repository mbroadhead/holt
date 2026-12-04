// Package driver is the interface every service backend implements.
package driver

import (
	"context"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/registry"
)

type Driver interface {
	Name() string
	Up(ctx context.Context, inst *registry.Instance, spec Spec) error
	Down(ctx context.Context, inst *registry.Instance) error
	Destroy(ctx context.Context, inst *registry.Instance) error
	Status(ctx context.Context, inst *registry.Instance) ([]ServiceStatus, error)
	// Instances names every instance this driver holds resources for.
	Instances(ctx context.Context) ([]string, error)
}

// Spec is everything an instance runs.
type Spec struct {
	Services []catalog.Resolved
	Apps     []App
	Network  *Network // nil: no policy
	Restore  *Restore // a new instance's data, from a snapshot
}

// Restore fills Services' data from snapshot Name before they first start.
type Restore struct {
	Name     string
	Services []string
}

// Snapshotter saves and deletes snapshots. A driver that cannot leaves it out.
type Snapshotter interface {
	// Snapshot copies the data of inst's services into snapshot name,
	// replacing it, with the services stopped meanwhile. It returns the
	// services it copied: those that keep data.
	Snapshot(ctx context.Context, inst *registry.Instance, name string, services []string) ([]string, error)
	DeleteSnapshot(ctx context.Context, name string) error
	// Snapshots names every snapshot this driver holds data for.
	Snapshots(ctx context.Context) ([]string, error)
}

// Network is a resolved network policy.
type Network struct {
	Egress map[string]Egress // every container and host member
	Links  [][2]string       // nil: every container reaches every other
	Host   map[string]bool   // members that run on the host
}

type Egress struct {
	Mode  string // deny, open, allow
	Allow []string
}

// ProxyKey is the port key of a host member's egress proxy.
func ProxyKey(member string) string { return "proxy-" + member }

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

// Usage is what one resource of an instance costs.
type Usage struct {
	Instance string  `json:"instance"` // empty: shared by every instance
	Snapshot string  `json:"snapshot,omitempty"`
	Service  string  `json:"service"`
	Kind     string  `json:"kind"` // container, volume, image
	Bytes    int64   `json:"bytes"`
	CPU      float64 `json:"cpu,omitempty"` // percent of one core
}

// Meter measures what instances cost. A driver that cannot leaves it out.
type Meter interface {
	// Memory is live memory and CPU per container, and the engine's memory limit.
	Memory(ctx context.Context) ([]Usage, int64, error)
	// Disk is disk per volume, container and image holt built for insts, and
	// everything the engine holds, holt's or not.
	Disk(ctx context.Context, insts []*registry.Instance) ([]Usage, int64, error)
}
