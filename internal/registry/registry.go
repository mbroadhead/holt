// Package registry is the machine-wide record of instances and their ports:
// one JSON file, read and written under an advisory lock, because parallel
// sessions in different worktrees run holt at the same moment.
package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Registry struct {
	Instances map[string]*Instance `json:"instances"`
	Snapshots map[string]*Snapshot `json:"snapshots,omitempty"` // by workspace or project
	Servers   map[string]*Server   `json:"servers,omitempty"`   // shared servers, by name
	// Claims says instances record Claimed; a registry from before had no
	// such record, and its adopted instances count as claimed (see load).
	Claims bool `json:"claims,omitempty"`
	// Legacy is a repo's project name from before bare repos and submodules
	// were named by their own folder, by git common dir: kept once seen, so
	// its snapshots and approvals outlive its last instance.
	Legacy map[string]string `json:"legacy,omitempty"`
}

// Server is one service server that every instance of a workspace or project
// shares, each with databases of its own (isolation: shared).
type Server struct {
	Name    string    `json:"name"` // <group>--<service>-<version>
	Group   string    `json:"group"`
	Service string    `json:"service"`
	Version string    `json:"version"`
	Port    int       `json:"port"`
	Created time.Time `json:"created"`
}

// Instance is the server as the driver sees it: an instance of one service.
func (s *Server) Instance() *Instance {
	return &Instance{Name: s.Name, Project: s.Group, State: "up",
		Ports: map[string]int{s.Service: s.Port}, Services: map[string]string{s.Service: s.Version}}
}

// DBPrefix is what an instance's databases on a shared server start with.
func DBPrefix(instance string) string { return strings.ReplaceAll(instance, "-", "_") }

// Snapshot is a saved copy of a main instance's service data, which new
// instances of the same workspace or project start from.
type Snapshot struct {
	Name     string            `json:"name"`
	From     string            `json:"from"`              // the instance it was taken from
	Services map[string]string `json:"services"`          // name -> version, of the volumes copied
	Done     map[string]bool   `json:"done,omitempty"`    // once-steps whose effect the data holds
	Shared   map[string]string `json:"shared,omitempty"`  // service -> server its template databases are on
	Drivers  map[string]string `json:"drivers,omitempty"` // service -> native, whose data is a directory copy
	Volumes  []string          `json:"volumes,omitempty"` // compose_files volumes copied, by key
	Created  time.Time         `json:"created"`
}

type Instance struct {
	Name     string            `json:"name"`
	Project  string            `json:"project"`
	Root     string            `json:"root"`
	Main     bool              `json:"main"`
	Keep     bool              `json:"keep,omitempty"` // holt keep: gc and prune never destroy it
	Branch   string            `json:"branch"`
	State    string            `json:"state"`    // adopted, up, down
	Ports    map[string]int    `json:"ports"`    // "web" and one per service
	Services map[string]string `json:"services"` // name -> version
	Preset   string            `json:"preset,omitempty"`
	Env      map[string]string `json:"env,omitempty"`     // holt.yml's env templates
	SetUp    bool              `json:"set_up"`            // after_create hooks have succeeded
	Claimed  bool              `json:"claimed,omitempty"` // from a registry before Checked: every shared server's databases of its prefix are its own
	Checked  []string          `json:"checked,omitempty"` // shared servers its database prefix was free on before it made any database there
	// Set for a workspace instance.
	Workspace string            `json:"workspace,omitempty"`
	Label     string            `json:"label,omitempty"`  // the instance's name after "<workspace>-"; "" for the main one
	Scoped    bool              `json:"scoped,omitempty"` // a scenario's: compose services named per component
	Sealed    bool              `json:"sealed,omitempty"` // a scenario's network: sealed
	Wires     []Wire            `json:"wires,omitempty"`
	Member    string            `json:"member,omitempty"`  // the member whose checkout is Root
	Members   map[string]Member `json:"members,omitempty"` // every member of the instance
	Off       []string          `json:"off,omitempty"`     // a scenario's components left off (start: manual)
	Ran       []string          `json:"ran,omitempty"`     // every component of it that ever ran here, for destroy
	Capture   bool              `json:"capture,omitempty"` // the last holt up had --capture
	Hosts     map[string]string `json:"hosts,omitempty"`   // port key -> hostname
	// Routes are routes: entries by hostname label, each the port key it
	// goes to; router.RouteHost names the host.
	Routes map[string]string `json:"routes,omitempty"`
	// Subdomains names the port keys (a member's, or web) whose route takes
	// every <label>.<host> too.
	Subdomains map[string]bool   `json:"subdomains,omitempty"`
	Done       map[string]bool   `json:"done,omitempty"`     // bootstrap steps marked once
	Policy     map[string]string `json:"policy,omitempty"`   // network policy per member and service
	Procs      []Proc            `json:"procs,omitempty"`    // host processes holt exec and holt start started
	Net        int               `json:"net,omitempty"`      // its /22 of 10.128.0.0/9 for policy networks, counted from 1; 0: none yet
	Started    []Proc            `json:"started,omitempty"`  // holt start --detach runs, each a holt of its own session
	Use        []string          `json:"use,omitempty"`      // holt use: compose profiles in place of the config's
	Profiles   []string          `json:"profiles,omitempty"` // the compose profiles on at the last holt up
	Compose    map[string][]int  `json:"compose,omitempty"`  // compose_files services -> container ports they publish
	Shared     map[string]string `json:"shared,omitempty"`   // service -> the shared server it uses
	Drivers    map[string]string `json:"drivers,omitempty"`  // service -> native; absent: compose
	Created    time.Time         `json:"created"`
	Updated    time.Time         `json:"updated"`
}

type Member struct {
	Checkout    string            `json:"checkout"`
	Pinned      bool              `json:"pinned,omitempty"`       // set by holt bind; never moved to another checkout by itself
	AppPort     int               `json:"app_port,omitempty"`     // container port, for a member run by compose
	Env         map[string]string `json:"env,omitempty"`          // templates from the workspace file
	Preset      string            `json:"preset,omitempty"`       // its checkout's preset; "none" for none
	ManifestEnv map[string]string `json:"manifest_env,omitempty"` // its holt.yml's env templates
	Component   string            `json:"component,omitempty"`    // the component of its repo it runs
	Owned       bool              `json:"owned,omitempty"`        // Checkout is a worktree holt made for a ref binding
	Ref         string            `json:"ref,omitempty"`          // the git ref an owned worktree checks out
	Image       string            `json:"image,omitempty"`        // runs this prebuilt image; nothing on disk
}

// Wire is one input of a component fed by another's output, as recorded at
// holt up: enough to give the consumer the right address wherever it runs.
type Wire struct {
	Consumer string `json:"consumer"`
	Need     string `json:"need"` // the consumer's env var
	Provider string `json:"provider"`
	Output   string `json:"output"`
	Kind     string `json:"kind"`              // http, sftp, tcp, ...: the address's scheme
	Service  string `json:"service,omitempty"` // the provider's compose service (<component>--<service>); "" for a host process or compose app
	Port     int    `json:"port,omitempty"`    // its container port; 0 for a host process
}

// Proc is a host process started with an instance's env. gc counts an
// instance with a live one as in use; top counts its memory.
type Proc struct {
	Pid     int       `json:"pid"`
	Member  string    `json:"member,omitempty"`
	Command string    `json:"command"`
	Started time.Time `json:"started"`
	Shares  []string  `json:"shares,omitempty"` // other members it runs for: a scope: checkout process under holt start --all
	Log     string    `json:"log,omitempty"`    // holt start --detach: where its output goes
}

// Alive reports whether pid still runs.
// shortcut: a recycled pid reads as alive; record the start time from ps if that bites.
func Alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// StartedBy reports whether pid started by t, give or take ps's one-second
// resolution; false when ps cannot tell.
func StartedBy(pid int, t time.Time) bool {
	out, err := exec.Command("ps", "-o", "etime=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	// [[dd-]hh:]mm:ss
	etime := strings.TrimSpace(string(out))
	var secs int
	if d, rest, ok := strings.Cut(etime, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return false
		}
		secs, etime = n*86400, rest
	}
	var hms int
	for _, p := range strings.Split(etime, ":") {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		hms = hms*60 + n
	}
	return !time.Now().Add(-time.Duration(secs+hms) * time.Second).After(t.Add(2 * time.Second))
}

// Self is the port key of the checkout holt up ran in: "web", or its member name.
func (i *Instance) Self() string {
	if i.Member != "" {
		return i.Member
	}
	return "web"
}

// StateDir is $HOLT_STATE_DIR, else $XDG_STATE_HOME/holt, else ~/.local/state/holt.
func StateDir() string {
	if d := os.Getenv("HOLT_STATE_DIR"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, DirName())
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", DirName())
}

// Setup is $HOLT_SETUP: a named setup beside the default one, with its own
// state and config dirs, Docker names and checkout env files. "" is the default.
func Setup() string { return os.Getenv("HOLT_SETUP") }

var setupName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// CheckSetup: a setup's name goes into dir and Docker project names, whose
// "_" separates it from the instance's.
func CheckSetup(name string) error {
	if name != "" && !setupName.MatchString(name) {
		return fmt.Errorf("setup %q: use lowercase letters, digits and -", name)
	}
	return nil
}

// DirName names a setup's dirs: holt, or holt-<setup>.
func DirName() string {
	if s := Setup(); s != "" {
		return "holt-" + s
	}
	return "holt"
}

// InstanceDir holds an instance's generated files (compose.yml and later data and logs).
func InstanceDir(name string) string {
	return filepath.Join(StateDir(), "instances", name)
}

// Read returns a snapshot under a shared lock.
func Read() (*Registry, error) {
	var out *Registry
	err := locked(syscall.LOCK_SH, func(r *Registry) (bool, error) {
		out = r
		return false, nil
	})
	return out, err
}

// Update runs fn under an exclusive lock and saves what it leaves, unless it errs.
func Update(fn func(*Registry) error) error {
	return locked(syscall.LOCK_EX, func(r *Registry) (bool, error) {
		return true, fn(r)
	})
}

// NetBlocks is how many /22 blocks 10.128.0.0/9 holds.
const NetBlocks = 8192

// NextNet is a block no instance holds, the one after start when it is
// free, as Instance.Net counts them; 0 when every block is taken.
func (r *Registry) NextNet(start uint32) int {
	taken := map[int]bool{}
	for _, inst := range r.Instances {
		taken[inst.Net] = true
	}
	for i := uint32(0); i < NetBlocks; i++ {
		if n := int((start+i)%NetBlocks) + 1; !taken[n] {
			return n
		}
	}
	return 0
}

// TakenPorts is every port any instance holds.
func (r *Registry) TakenPorts() map[int]bool {
	taken := map[int]bool{}
	for _, inst := range r.Instances {
		for _, p := range inst.Ports {
			taken[p] = true
		}
	}
	for _, s := range r.Servers {
		taken[s.Port] = true
	}
	return taken
}

func locked(how int, fn func(*Registry) (bool, error)) error {
	dir := StateDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "registry.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), how); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	path := filepath.Join(dir, "registry.json")
	r := &Registry{Instances: map[string]*Instance{}, Snapshots: map[string]*Snapshot{}, Servers: map[string]*Server{}}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(data, r); err != nil {
			return err
		}
		if r.Instances == nil {
			r.Instances = map[string]*Instance{}
		}
		if r.Snapshots == nil {
			r.Snapshots = map[string]*Snapshot{}
		}
		if r.Servers == nil {
			r.Servers = map[string]*Server{}
		}
		if !r.Claims {
			// An instance adopted before Claimed existed may hold databases a
			// failed first up made: trusted as its own, so up and destroy work.
			for _, inst := range r.Instances {
				inst.Claimed = true
			}
		}
	}
	r.Claims = true
	save, err := fn(r)
	if err != nil || !save {
		return err
	}
	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	// Write then rename, so a crash never leaves half a registry.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
