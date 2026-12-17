// Package driver is the interface every service backend implements.
package driver

import (
	"context"
	"fmt"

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
	// Files are sets of compose files whose services run beside Services.
	// Each set is loaded on its own, so its relative paths resolve from its
	// own first file, as docker compose resolves them; one member's files
	// form a set, the workspace file's another.
	Files    [][]string
	Profiles []string          // compose profiles of Files to turn on
	Env      map[string]string // variables Files and Components interpolate, such as HOLT_CHECKOUT_<MEMBER>
	// A scenario's components, each with its own compose files, whose
	// services and volumes are named <component>--<name>.
	Components []Component
	// Secrets is what holt hands each container, by its name in the
	// instance: a workspace member's app, or <component>--<service>.
	Secrets map[string]Delivery
	// Config, when set, gets the rendered compose file, and Up does nothing else.
	Config *[]byte
	// Prune writes the compose file and removes the containers it no longer
	// has, and nothing else: it builds, starts and recreates nothing.
	Prune bool
}

// SecretDir is where a container finds the secrets holt delivers to it.
const SecretDir = "/run/holt/secrets"

// Delivery is the secrets of one container: each a file holt wrote on the
// host, mounted read-only at SecretDir/<NAME> and named in <NAME>_FILE.
type Delivery struct {
	Files map[string]string // secret name -> host file
	// Env also sets each as an env var, through holt __env-exec as the
	// container's entrypoint, for apps that read env vars only.
	Env bool
}

// Component is one scenario component's compose files.
type Component struct {
	Name     string
	Files    []string
	Profiles []string
	Env      map[string]string // added to each of its services: its wired needs
	Expose   map[string][]int  // per service, container ports its outputs need published beyond its own
	Image    string            // run this image in place of its one service that builds
}

// Importer runs services from compose files a repo already has. A driver
// that cannot leaves it out.
type Importer interface {
	// Published is, per service of the file sets, the container ports it
	// publishes. Each gets an allocated loopback port: key the service for
	// the first, service-<port> for the rest. env is what the files interpolate.
	Published(ctx context.Context, sets [][]string, profiles []string, env map[string]string) (map[string][]int, error)
}

// PortKey is the port key of a compose file service's i-th published port.
func PortKey(service string, i, target int) string {
	if i == 0 {
		return service
	}
	return fmt.Sprintf("%s-%d", service, target)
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
	// A scenario's: per container, the name it answers to on a link
	// network shared with another container of its component.
	Alias map[string]string
	// A scenario's: relays to host processes, by provider, for the
	// containers that consume them.
	Relays map[string]Relay
	// Intercept answers these hosts from a TLS front end that forwards to
	// a container; sorted by host.
	Intercept []Intercept
	// NoCABundle is the containers that keep their own trust store.
	NoCABundle map[string]bool
	// Capture, when set, answers every name nothing in the instance claims
	// with a capture container, which logs what connects; every container's
	// egress is then deny.
	Capture *Capture
}

// Intercept is one host a container answers for.
type Intercept struct {
	Host string
	To   string // container
	Port int
	HTTP bool // also plain http on port 80
}

// Capture is what capture forwards to the real host: nothing, "*" for all,
// or the listed domains (*.example.com also matches example.com).
type Capture struct {
	Forward []string
}

// Relay carries containers of a sealed scenario to a host process's port.
type Relay struct {
	Port      int
	Consumers []string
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
	Image      string // run this image instead of building Context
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

// Console gives the commands that stream an instance's logs and run a command
// in one of its containers, for the CLI to exec on the terminal. A driver
// that cannot leaves it out.
type Console interface {
	LogsCommand(inst *registry.Instance, services []string, follow bool) ([]string, error)
	ExecCommand(inst *registry.Instance, service string, cmd []string, tty bool) ([]string, error)
}

// SQLRunner runs SQL on an instance's postgres. A driver that cannot leaves it out.
type SQLRunner interface {
	// SQL runs one statement as the superuser and returns the output's fields.
	SQL(ctx context.Context, inst *registry.Instance, service, sql string) ([]string, error)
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
