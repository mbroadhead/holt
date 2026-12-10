package orchestrator

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/registry"
)

// Confirm asks a person to approve; nil, or false, refuses. The CLI sets it
// only when it has a terminal, so an agent's shell or CI can never approve.
var Confirm func(prompt string) bool

// defaultGrant is what a config with no network policy allows. On its own it
// needs no approval: the first use of a plain project or workspace asks nothing.
const defaultGrant = "egress * open"

// Grants is what a plan allows that a person must approve before it widens:
// container egress, links between containers, and each secret's source.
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
			g = append(g, "secret "+name+" from "+v.From)
		}
	}
	slices.Sort(g)
	return g
}

type approval struct {
	Grants   []string  `json:"grants"`
	Approved time.Time `json:"approved"`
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

func writeApproval(group string, grants []string) error {
	path := approvalPath(group)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(approval{Grants: grants, Approved: time.Now()}, "", "  ")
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
	record = slices.Clone(cur)
	for _, g := range snaps {
		if slices.Contains(have, g) || snapshot {
			record = append(record, g)
		}
	}
	slices.Sort(record)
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

// Pending is the plan's grants that were never approved, or were removed since.
func Pending(plan Plan) ([]string, error) {
	p, _, _, err := pending(plan, false)
	return p, err
}

// ErrNotApproved is returned when a config widened and no person approved it.
var ErrNotApproved = errors.New("not approved")

// approve checks the plan against the approved grants. Narrowing is recorded
// silently, so a grant removed and re-added asks again; widening needs Confirm.
// With snapshot it also needs the plan's snapshot grants.
func approve(plan Plan, snapshot bool) error {
	pend, record, a, err := pending(plan, snapshot)
	if err != nil {
		return err
	}
	if len(pend) == 0 {
		if a == nil || !slices.Equal(a.Grants, record) {
			return writeApproval(plan.Group, record)
		}
		return nil
	}
	prompt := fmt.Sprintf("%s now grants:\n  %s\nApprove?", plan.Group, strings.Join(pend, "\n  "))
	if Confirm == nil || !Confirm(prompt) {
		return fmt.Errorf("%w: %s now grants %s; a person must run holt approve in a terminal in this checkout",
			ErrNotApproved, plan.Group, strings.Join(pend, ", "))
	}
	return writeApproval(plan.Group, record)
}

// Approve is holt approve: it asks for whatever is pending in the checkout at
// dir, snapshot grants included, so a later holt snapshot needs no person.
func Approve(dir string) ([]string, error) {
	plan, err := Resolve(dir)
	if err != nil {
		return nil, err
	}
	pend, _, _, err := pending(plan, true)
	if err != nil || len(pend) == 0 {
		return nil, err
	}
	return pend, approve(plan, true)
}
