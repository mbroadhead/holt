package orchestrator

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/secrets"
	"github.com/mbroadhead/holt/internal/workspace"
)

// Confirm asks a person to approve; nil, or false, refuses. The CLI sets it
// only when it has a terminal, so an agent's shell or CI can never approve.
var Confirm func(prompt string) bool

// defaultGrant is what a config with no network policy allows. On its own it
// needs no approval: the first use of a plain project or workspace asks nothing.
const defaultGrant = "egress * open"

// Grants is what a plan allows that a person must approve before it widens:
// container egress, links between containers, intercepted hosts, each
// secret's source, and each container a secret is delivered to.
func Grants(plan Plan) []string {
	var g []string
	if nw := plan.Network; nw == nil {
		g = append(g, defaultGrant)
	} else {
		for name, e := range nw.Egress {
			switch e.Mode {
			case "open":
				g = append(g, "egress "+name+" open")
			case "allow":
				for _, d := range e.Allow {
					g = append(g, "egress "+name+" allow "+d)
				}
			}
		}
		if nw.Links == nil {
			g = append(g, "link * *") // every container reaches every other
		}
		for _, l := range nw.Links {
			g = append(g, "link "+l[0]+" "+l[1])
		}
		for _, i := range nw.Intercept {
			// A real name answered by a container of the instance instead.
			g = append(g, "intercept "+i.Host)
		}
		if nw.Capture != nil {
			for _, d := range nw.Capture.Forward {
				g = append(g, "capture forward "+d) // logged, then sent to the real host
			}
		}
		for provider, r := range nw.Relays {
			for _, c := range r.Consumers {
				g = append(g, "relay "+c+" "+provider) // a container reaches a host process
			}
		}
	}
	for name, v := range plan.Secrets.Values {
		switch {
		case v.Value != "": // a literal in holt.local.yml grants nothing the writer did not have
		case v.Mint != "":
			g = append(g, "secret "+name+" mint "+v.Mint)
			if v.Revoke != "" {
				g = append(g, "secret "+name+" revoke "+v.Revoke)
			}
		default:
			// Where it comes from and where a copy is written, settings and
			// recipients included: a changed project or added recipient asks again.
			g = append(g, "secret "+name+" from "+v.From+plan.Secrets.Describe(name, v.From))
			if v.Keep != "" {
				g = append(g, "secret "+name+" keep "+v.Keep+plan.Secrets.Describe(name, v.Keep))
			}
		}
	}
	for c, d := range plan.Deliver {
		for _, name := range d.Names {
			// A new container reading it, which may reach what the others cannot.
			g = append(g, "secret "+name+" to "+c)
		}
	}
	if plan.Workspace != nil {
		g = append(g, plan.Workspace.Trust...) // a remote source's commands and compose folders
	}
	slices.Sort(g)
	return g
}

type approval struct {
	Grants   []string  `json:"grants"`
	Approved time.Time `json:"approved"`
	Commit   string    `json:"commit,omitempty"` // a remote workspace source's, when approved
}

func approvalPath(group string) string {
	return filepath.Join(registry.StateDir(), "approved", group+".json")
}

func readApproval(group string) (*approval, error) {
	data, err := os.ReadFile(approvalPath(group))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a approval
	return &a, json.Unmarshal(data, &a)
}

func writeApproval(group string, grants []string, commit string) error {
	path := approvalPath(group)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(approval{Grants: grants, Approved: time.Now(), Commit: commit}, "", "  ")
	// A temp file of its own: parallel ups approving the same group must not
	// rename each other's file away.
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// SnapshotGrants is what copying the plan's compose_files volumes into a
// snapshot, and from it into every new instance, needs a person to approve.
// Such a volume may hold anything, a production dump included, and the
// grant covers every one: a marker in holt.yml an agent could delete would
// not hold. Catalog services' volumes need none.
func SnapshotGrants(plan Plan) []string {
	var g []string
	for _, v := range plan.Volumes {
		g = append(g, "snapshot volume "+v)
	}
	return g
}

// pending is what the plan needs that was never approved, or was removed
// since; with snapshot, its snapshot grants too. record is what the approval
// file should then hold: approved snapshot grants survive holt up, which does
// not check them, as long as their volume is still in the plan.
func pending(plan Plan, snapshot bool) (pending, record []string, a *approval, err error) {
	if a, err = readApproval(plan.Group); err != nil {
		return nil, nil, nil, err
	}
	var have []string
	if a != nil {
		have = a.Grants
	}
	cur, snaps := Grants(plan), SnapshotGrants(plan)
	if len(plan.Also) > 0 {
		cur = append(cur, plan.Also...)
		slices.Sort(cur)
		cur = slices.Compact(cur)
	}
	record = slices.Clone(cur)
	for _, g := range snaps {
		if slices.Contains(have, g) || snapshot {
			record = append(record, g)
		}
	}
	// The scenario's approval is one for all its instances: what a component
	// that is off here needs stays approved, for when it is on, here or elsewhere.
	if gone := slices.DeleteFunc(slices.Clone(have), func(g string) bool { return slices.Contains(record, g) }); len(gone) > 0 && len(plan.Off) > 0 {
		still := plan.offGrants(true)
		record = append(record, slices.DeleteFunc(gone, func(g string) bool { return !slices.Contains(still, g) })...)
	}
	slices.Sort(record)
	record = slices.Compact(record)
	want := cur
	if a == nil && slices.Equal(cur, []string{defaultGrant}) {
		want = nil // a plain project's first use asks nothing
	}
	if snapshot {
		want = append(slices.Clone(want), snaps...)
	}
	for _, g := range want {
		if !slices.Contains(have, g) {
			pending = append(pending, g)
		}
	}
	return pending, record, a, nil
}

// offGrants is what the components that are off here need, all on at once,
// else each beside the ones on, as for two that exclude each other. One that
// cannot be read is left out, so it asks again: held, which makes no worktree,
// also one at a ref that runs nowhere; otherwise with a warning.
func (p Plan) offGrants(held bool) []string {
	grants := func(sel selection) ([]string, error) {
		sel.named, sel.held = true, held
		w, err := resolve(p.ID.Root, p.Label, true, p.Workspace.Name, false, sel)
		if err != nil {
			return nil, err
		}
		return append(Grants(w), SnapshotGrants(w)...), nil
	}
	if len(p.Off) == 0 {
		return nil
	}
	if g, err := grants(selection{all: true}); err == nil {
		return g
	}
	var out []string
	for _, name := range p.Off {
		g, err := grants(selection{only: append(slices.Collect(maps.Keys(p.Members)), name), exact: true})
		if err != nil && !held {
			warn("what component %s, which is off, needs is not asked for: %v", name, err)
		}
		out = append(out, g...)
	}
	return out
}

// Pending is the plan's grants that were never approved, or were removed since.
func Pending(plan Plan) ([]string, error) {
	p, _, _, err := pending(plan, false)
	return p, err
}

// ErrNotApproved is returned when a config widened and no person approved it.
var ErrNotApproved = errors.New("not approved")

// Approve is approve for a command outside holt up that reaches a secret's
// source, such as holt secret pull: a command: source is shell from holt.yml.
// It skips holt up's unbound check: these commands touch named secrets, not
// every credential the workspace uses.
func (p Plan) Approve() error { return approveGrants(p, false, false) }

// approve checks the plan against the approved grants. Narrowing is recorded
// silently, so a grant removed and re-added asks again; widening needs Confirm.
// With snapshot it also needs the plan's snapshot grants.
func approve(plan Plan, snapshot bool) error {
	if ws := plan.Workspace; ws != nil {
		// Unbound by the workspace, but a member's holt.yml or holt.local.yml may supply it.
		var unbound []string
		for _, u := range ws.Unbound {
			if f := strings.Fields(u); len(f) == 0 || plan.Secrets.Values[f[len(f)-1]] == (secrets.Value{}) {
				unbound = append(unbound, u)
			}
		}
		if len(unbound) > 0 {
			return fmt.Errorf("%w: %s; run holt integrations discover, or bind it in %s", workspace.ErrUnbound, strings.Join(unbound, ", "), config.BindingsPath())
		}
	}
	return approveGrants(plan, snapshot, false)
}

// approveTrust is holt up's check, before it moves any ref worktree, of the
// remote workspace file's own trust lines, a component's ref among them: a
// changed ref is approved before its code is checked out. Only those lines:
// they read no worktree, so a stale one can neither fail the check nor ask
// for grants only its old holt.yml has.
func approveTrust(dir, scenario string) error {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return err
	}
	m, err := manifest.Load(id.Root)
	if err != nil {
		return err
	}
	ws, _, err := workspaceFor(id, or(scenario, m.Workspace))
	if err != nil || ws == nil || len(ws.Trust) == 0 {
		return err
	}
	return approveGrants(Plan{Group: ws.Name, Workspace: ws}, false, true)
}

// approveGrants is approve without the unbound check. widenOnly asks only for
// the workspace's trust lines and keeps every grant approved before: the
// plan is approveTrust's, which holds nothing else of the workspace's.
func approveGrants(plan Plan, snapshot, widenOnly bool) error {
	pend, record, a, err := pending(plan, snapshot)
	if err != nil {
		return err
	}
	if widenOnly {
		pend = slices.DeleteFunc(pend, func(g string) bool { return !slices.Contains(plan.Workspace.Trust, g) })
		if len(pend) == 0 {
			return nil
		}
		record = pend
		if a != nil {
			record = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(a.Grants), pend...))))
		}
	}
	var commit, moved string
	if ws := plan.Workspace; ws != nil && ws.Source != nil {
		commit = ws.Commit
		if a != nil && a.Commit != "" && a.Commit != commit {
			moved = fmt.Sprintf("\n%s moved since the last approval: git -C %s diff %.12s %.12s", ws.Source, ws.Source.Dir(), a.Commit, commit)
		}
	}
	if len(pend) == 0 {
		if a != nil && a.Commit != "" {
			commit = a.Commit // the diff a person sees runs from what a person last approved
		}
		if a == nil || !slices.Equal(a.Grants, record) || a.Commit != commit {
			return writeApproval(plan.Group, record, commit)
		}
		return nil
	}
	prompt := fmt.Sprintf("%s now grants:\n  %s%s\nApprove?", plan.Group, strings.Join(pend, "\n  "), moved)
	if Confirm == nil || !Confirm(prompt) {
		return fmt.Errorf("%w: %s now grants %s; a person must run holt approve in a terminal in this checkout",
			ErrNotApproved, plan.Group, strings.Join(pend, ", "))
	}
	return writeApproval(plan.Group, record, commit)
}

// Approve is holt approve: it asks for whatever is pending in the checkout at
// dir, snapshot grants included, so a later holt snapshot needs no person.
func Approve(dir, name string) ([]string, error) {
	plan, err := ResolveNamed(dir, name) // "": the checkout's own
	if err != nil {
		return nil, err
	}
	plan.Also = plan.offGrants(false) // what holt up --only will need, too
	pend, _, _, err := pending(plan, true)
	if err != nil || len(pend) == 0 {
		return nil, err
	}
	return pend, approve(plan, true)
}
