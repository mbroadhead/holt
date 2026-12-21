package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/workspace"
)

// Scope narrows the machine view to a workspace (or project) or one instance.
// Empty, it is every instance, plus shared and orphaned resources.
type Scope struct{ Workspace, Instance string }

func (s Scope) all() bool { return s.Workspace == "" && s.Instance == "" }

func (s Scope) has(inst *registry.Instance) bool {
	return (s.Workspace == "" || Group(inst) == s.Workspace) && (s.Instance == "" || inst.Name == s.Instance)
}

// Group is an instance's workspace, or its project when it has none.
func Group(inst *registry.Instance) string {
	if inst.Workspace != "" {
		return inst.Workspace
	}
	return inst.Project
}

// Idle is how long since holt last started, stopped or ran something in inst;
// zero while a process holt exec or holt start started there still runs.
func Idle(inst *registry.Instance, now time.Time) time.Duration {
	for _, p := range inst.Procs {
		if registry.Alive(p.Pid) {
			return 0
		}
	}
	return now.Sub(inst.Updated)
}

// Attach records pid, about to become command, as a host process of the
// instance, drops dead ones, and marks the instance used now.
func Attach(name, member string, pid int, command string, shares ...string) error {
	return registry.Update(func(r *registry.Registry) error {
		inst := r.Instances[name]
		if inst == nil {
			return nil
		}
		var live []registry.Proc
		for _, p := range inst.Procs {
			if p.Pid != pid && registry.Alive(p.Pid) {
				live = append(live, p)
			}
		}
		now := time.Now()
		inst.Procs = append(live, registry.Proc{Pid: pid, Member: member, Command: command, Started: now, Shares: shares})
		inst.Updated = now
		return nil
	})
}

// Row is one line of holt top or holt du.
type Row struct {
	Workspace string  `json:"workspace"`
	Instance  string  `json:"instance"`
	Service   string  `json:"service"`
	Bytes     int64   `json:"bytes"`
	CPU       float64 `json:"cpu,omitempty"`
	State     string  `json:"state,omitempty"`
	IdleSecs  int64   `json:"idle_seconds,omitempty"`
}

type Report struct {
	Rows  []Row `json:"rows"`
	Total int64 `json:"total"`
	Limit int64 `json:"limit,omitempty"` // top: the container engine's memory
	Host  int64 `json:"host,omitempty"`  // top: memory of host processes
	Other int64 `json:"other,omitempty"` // du --all: engine disk holt does not own
}

func (o Orchestrator) meter() (driver.Meter, error) {
	if m, ok := o.Driver.(driver.Meter); ok {
		return m, nil
	}
	return nil, fmt.Errorf("the %s driver cannot measure usage", o.Driver.Name())
}

// Top is live memory and CPU per workspace, instance and service: containers,
// and the process trees holt exec and holt start started on the host.
func (o Orchestrator) Top(ctx context.Context, s Scope) (Report, error) {
	m, err := o.meter()
	if err != nil {
		return Report{}, err
	}
	reg, err := registry.Read()
	if err != nil {
		return Report{}, err
	}
	usages, limit, err := m.Memory(ctx)
	if err != nil {
		return Report{}, err
	}
	rows := rowsOf(reg, s, usages)
	ps, err := processes(ctx)
	if err != nil {
		return Report{}, err
	}
	var host int64
	for _, inst := range reg.Instances {
		if !s.has(inst) {
			continue
		}
		for _, p := range inst.Procs {
			if !registry.Alive(p.Pid) {
				continue
			}
			rss, cpu := treeUsage(ps, p.Pid)
			host += rss
			rows = append(rows, Row{Workspace: Group(inst), Instance: inst.Name, Service: p.Member + " (host " + strconv.Itoa(p.Pid) + ")", Bytes: rss, CPU: cpu})
		}
	}
	rep := finish(reg, rows)
	rep.Limit, rep.Host = limit, host
	return rep, nil
}

// Du is disk per workspace, instance and service. With all, Other is the
// engine's disk that holt does not own, so Total+Other matches docker system df.
func (o Orchestrator) Du(ctx context.Context, s Scope, all bool) (Report, error) {
	m, err := o.meter()
	if err != nil {
		return Report{}, err
	}
	reg, err := registry.Read()
	if err != nil {
		return Report{}, err
	}
	var insts []*registry.Instance
	for _, inst := range reg.Instances {
		insts = append(insts, inst)
	}
	usages, total, err := m.Disk(ctx, insts)
	if err != nil {
		return Report{}, err
	}
	rep := finish(reg, rowsOf(reg, s, usages))
	if all {
		var ours int64
		for _, u := range usages {
			ours += u.Bytes
		}
		rep.Other = max(total-ours, 0)
	}
	return rep, nil
}

// rowsOf sums usages per instance and service. Resources of no instance
// (shared images, orphans) appear only when the scope is everything.
func rowsOf(reg *registry.Registry, s Scope, usages []driver.Usage) []Row {
	sum := map[[3]string]*Row{}
	var order [][3]string
	for _, u := range usages {
		r := Row{Instance: u.Instance, Service: u.Service}
		inst := reg.Instances[u.Instance]
		switch {
		case u.Snapshot != "":
			g, label := SnapshotGroup(u.Snapshot)
			if s.Instance != "" || (s.Workspace != "" && s.Workspace != g) {
				continue
			}
			r.Workspace, r.Instance = g, "(snapshot)"
			if label != "" {
				r.Instance = "(snapshot " + label + ")"
			}
		case reg.Servers[u.Instance] != nil:
			srv := reg.Servers[u.Instance]
			if s.Instance != "" || (s.Workspace != "" && s.Workspace != srv.Group) {
				continue
			}
			r.Workspace, r.Instance = srv.Group, "(shared)"
		case u.Instance == "":
			if !s.all() {
				continue
			}
			r.Workspace, r.Instance = "(shared)", "images"
		case inst == nil:
			if !s.all() {
				continue
			}
			r.Workspace = "(orphan)"
		case !s.has(inst):
			continue
		default:
			r.Workspace = Group(inst)
			if u.Kind == "image" {
				r.Service += " image"
			}
		}
		k := [3]string{r.Workspace, r.Instance, r.Service}
		if sum[k] == nil {
			sum[k] = &r
			order = append(order, k)
		}
		sum[k].Bytes += u.Bytes
		sum[k].CPU += u.CPU
	}
	rows := make([]Row, 0, len(order))
	for _, k := range order {
		rows = append(rows, *sum[k])
	}
	return rows
}

// finish fills instance state and idle time, totals, and sorts largest
// first: workspaces by their total, instances within, then services.
func finish(reg *registry.Registry, rows []Row) Report {
	now := time.Now()
	ws, in := map[string]int64{}, map[string]int64{}
	var rep Report
	for i := range rows {
		r := &rows[i]
		ws[r.Workspace] += r.Bytes
		in[r.Instance] += r.Bytes
		rep.Total += r.Bytes
		if inst := reg.Instances[r.Instance]; inst != nil {
			r.State = inst.State
			r.IdleSecs = int64(Idle(inst, now).Seconds())
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Workspace != b.Workspace {
			if ws[a.Workspace] != ws[b.Workspace] {
				return ws[a.Workspace] > ws[b.Workspace]
			}
			return a.Workspace < b.Workspace
		}
		if a.Instance != b.Instance {
			if in[a.Instance] != in[b.Instance] {
				return in[a.Instance] > in[b.Instance]
			}
			return a.Instance < b.Instance
		}
		if a.Bytes != b.Bytes {
			return a.Bytes > b.Bytes
		}
		return a.Service < b.Service
	})
	rep.Rows = rows
	return rep
}

type proc struct {
	ppid int
	rss  int64 // bytes
	cpu  float64
}

func processes(ctx context.Context) (map[int]proc, error) {
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,rss=,%cpu=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	ps := map[int]proc{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 4 {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		ppid, _ := strconv.Atoi(f[1])
		kb, _ := strconv.ParseInt(f[2], 10, 64)
		cpu, _ := strconv.ParseFloat(f[3], 64)
		ps[pid] = proc{ppid, kb * 1024, cpu}
	}
	return ps, nil
}

// treeUsage sums the memory and CPU of root and every descendant.
func treeUsage(ps map[int]proc, root int) (int64, float64) {
	kids := map[int][]int{}
	for pid, p := range ps {
		kids[p.ppid] = append(kids[p.ppid], pid)
	}
	var rss int64
	var cpu float64
	stack := []int{root}
	for len(stack) > 0 {
		pid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		p, ok := ps[pid]
		if !ok {
			continue
		}
		rss, cpu = rss+p.rss, cpu+p.cpu
		stack = append(stack, kids[pid]...)
	}
	return rss, cpu
}

// GCItem is one instance gc stops or destroys, or would.
type GCItem struct {
	Action   string `json:"action"` // stop, destroy
	Instance string `json:"instance"`
	IdleSecs int64  `json:"idle_seconds"`
}

// GC stops instances that are up and idle longer than idle and, when
// destroyAfter is set, destroys those down longer than it. Main checkouts'
// instances and kept ones (holt keep) are never destroyed. With apply it acts; otherwise it reports.
// Each action re-reads the registry first, so an instance used meanwhile is kept.
func (o Orchestrator) GC(ctx context.Context, s Scope, idle, destroyAfter time.Duration, apply bool) ([]GCItem, error) {
	reg, err := registry.Read()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var items []GCItem
	for _, inst := range reg.Instances {
		if !s.has(inst) {
			continue
		}
		if a := gcAction(inst, now, idle, destroyAfter); a != "" {
			items = append(items, GCItem{a, inst.Name, int64(Idle(inst, now).Seconds())})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Instance < items[j].Instance })
	if !apply {
		return items, nil
	}
	var done []GCItem
	for _, it := range items {
		cur, err := registry.Read()
		if err != nil {
			return done, err
		}
		inst := cur.Instances[it.Instance]
		if inst == nil || gcAction(inst, time.Now(), idle, destroyAfter) != it.Action {
			continue
		}
		t := Target{Instance: it.Instance}
		if it.Action == "stop" {
			_, err = o.Down(ctx, t)
		} else {
			_, err = o.Destroy(ctx, t)
		}
		if err != nil {
			return done, errors.Join(fmt.Errorf("%s %s", it.Action, it.Instance), err)
		}
		done = append(done, it)
	}
	return done, nil
}

// Keep marks an instance kept, or not: holt gc --destroy-after and holt
// prune then leave it and its data alone, as a long-lived copy of
// production data needs. gc still stops it when idle.
func Keep(t Target, keep bool) (*registry.Instance, error) {
	inst, _, err := find(t)
	if err != nil {
		return nil, err
	}
	err = registry.Update(func(reg *registry.Registry) error {
		cur := reg.Instances[inst.Name]
		if cur == nil {
			return fmt.Errorf("no instance %q: holt ls lists them", inst.Name)
		}
		cur.Keep, inst = keep, cur
		return nil
	})
	return inst, err
}

func gcAction(inst *registry.Instance, now time.Time, idle, destroyAfter time.Duration) string {
	d := Idle(inst, now)
	switch {
	case inst.State == "up" && d > idle:
		return "stop"
	case destroyAfter > 0 && inst.State == "down" && d > destroyAfter && !inst.Main && !inst.Keep:
		return "destroy"
	}
	return ""
}

// Overview is the machine at a glance: every workspace and scenario file,
// and every instance with its services' health.
type Overview struct {
	Groups []*OverviewGroup `json:"groups"`
}

// OverviewGroup is a workspace, a scenario, or a project: the instances of a
// repo that no workspace file names.
type OverviewGroup struct {
	Name      string             `json:"name"`
	Kind      string             `json:"kind"` // workspace, scenario, project
	File      string             `json:"file,omitempty"`
	Members   []string           `json:"members,omitempty"`
	Instances []OverviewInstance `json:"instances,omitempty"`
	Servers   []*registry.Server `json:"servers,omitempty"`   // shared servers
	Snapshots []string           `json:"snapshots,omitempty"` // labels; "" is the default one
}

type OverviewInstance struct {
	Instance *registry.Instance     `json:"instance"`
	Services []driver.ServiceStatus `json:"services"` // asked of the driver only while the instance is up
	// Hosts is, while the instance is up, what serves each of its web or
	// member ports: listening (something answers), running (a process holt
	// started is alive but nothing answers yet), stopped (its route answers
	// 502), or "" for a key with neither a port nor a process.
	Hosts map[string]string `json:"hosts,omitempty"`
	// Idle: up, yet no container runs and nothing serves its ports. Its ports
	// and routes are held for nothing.
	Idle bool `json:"idle,omitempty"`
	// RunsIn names the workspace instances that run this project instance's
	// checkout as a member: the project instance is likely left over.
	RunsIn []string `json:"runs_in,omitempty"`
}

// Host states of OverviewInstance.Hosts.
const (
	HostListening = "listening"
	HostRunning   = "running"
	HostStopped   = "stopped"
)

// HostKeys are an instance's web or member port keys, as holt status lists them.
func HostKeys(inst *registry.Instance) []string {
	if len(inst.Members) == 0 {
		return []string{"web"}
	}
	return slices.Sorted(maps.Keys(inst.Members))
}

// answers reports whether something accepts connections on a loopback port.
var answers = func(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// hostState is what serves inst's port key: see OverviewInstance.Hosts.
func hostState(inst *registry.Instance, key string) string {
	if p := inst.Ports[key]; p != 0 && answers(p) {
		return HostListening
	}
	for _, p := range slices.Concat(inst.Procs, inst.Started) {
		mine := p.Member == key || p.Member == "" && (key == "web" || key == inst.Member)
		if mine && registry.Alive(p.Pid) {
			return HostRunning
		}
	}
	if inst.Ports[key] == 0 {
		return "" // nothing to serve: no port, no process
	}
	return HostStopped
}

// annotate fills oi's Hosts and Idle.
func (oi *OverviewInstance) annotate() {
	inst := oi.Instance
	if inst.State != "up" {
		return
	}
	oi.Hosts = map[string]string{}
	oi.Idle = len(inst.Shared) == 0 // its shared servers hold its databases
	for _, k := range HostKeys(inst) {
		oi.Hosts[k] = hostState(inst, k)
		if oi.Hosts[k] == HostListening || oi.Hosts[k] == HostRunning {
			oi.Idle = false
		}
	}
	for _, s := range oi.Services {
		if s.State == "running" || s.State == "restarting" || s.State == "paused" {
			oi.Idle = false
		}
	}
}

// runsIn names the workspace instances of reg that are up with a member checked out at root.
func runsIn(reg *registry.Registry, root string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(reg.Instances)) {
		inst := reg.Instances[name]
		if inst.Workspace == "" || inst.State != "up" {
			continue
		}
		for _, m := range inst.Members {
			if m.Checkout == root {
				out = append(out, name)
				break
			}
		}
	}
	return out
}

// Overview reads every workspace file and the registry, and asks the driver
// for the services of each instance that is up.
func (o Orchestrator) Overview(ctx context.Context) (Overview, error) {
	all, err := workspace.All()
	if err != nil {
		return Overview{}, err
	}
	reg, err := registry.Read()
	if err != nil {
		return Overview{}, err
	}
	groups := map[string]*OverviewGroup{}
	group := func(name string) *OverviewGroup {
		if groups[name] == nil {
			groups[name] = &OverviewGroup{Name: name, Kind: "project"}
		}
		return groups[name]
	}
	for _, ws := range all {
		g := group(ws.Name)
		g.Kind, g.File, g.Members = "workspace", ws.File, slices.Sorted(maps.Keys(ws.Members))
		if ws.Scoped {
			g.Kind = "scenario"
		}
	}
	// shortcut: one driver call per up instance, in turn; run them at once if a machine holds dozens.
	for _, name := range slices.Sorted(maps.Keys(reg.Instances)) {
		inst := reg.Instances[name]
		var sts []driver.ServiceStatus
		if inst.State == "up" {
			if sts, err = o.Driver.Status(ctx, inst); err != nil {
				return Overview{}, fmt.Errorf("%s: %w", name, err)
			}
		}
		oi := OverviewInstance{Instance: inst, Services: sts}
		oi.annotate()
		if inst.Workspace == "" && inst.State == "up" {
			oi.RunsIn = runsIn(reg, inst.Root)
		}
		g := group(Group(inst))
		g.Instances = append(g.Instances, oi)
	}
	for _, name := range slices.Sorted(maps.Keys(reg.Servers)) {
		g := group(reg.Servers[name].Group)
		g.Servers = append(g.Servers, reg.Servers[name])
	}
	for _, id := range slices.Sorted(maps.Keys(reg.Snapshots)) {
		name, label := SnapshotGroup(reg.Snapshots[id].Name)
		g := group(name)
		g.Snapshots = append(g.Snapshots, label)
	}
	var out Overview
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		out.Groups = append(out.Groups, groups[name])
	}
	return out, nil
}
