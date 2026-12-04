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
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Pending is the plan's grants that were never approved, or were removed since.
func Pending(plan Plan) ([]string, error) {
	a, err := readApproval(plan.Group)
	if err != nil {
		return nil, err
	}
	cur := Grants(plan)
	if a == nil {
		if slices.Equal(cur, []string{defaultGrant}) {
			return nil, nil
		}
		return cur, nil
	}
	var pending []string
	for _, g := range cur {
		if !slices.Contains(a.Grants, g) {
			pending = append(pending, g)
		}
	}
	return pending, nil
}

// ErrNotApproved is returned when a config widened and no person approved it.
var ErrNotApproved = errors.New("not approved")

// approve checks the plan against the approved grants. Narrowing is recorded
// silently, so a grant removed and re-added asks again; widening needs Confirm.
func approve(plan Plan) error {
	pending, err := Pending(plan)
	if err != nil {
		return err
	}
	cur := Grants(plan)
	if len(pending) == 0 {
		if a, _ := readApproval(plan.Group); a == nil || !slices.Equal(a.Grants, cur) {
			return writeApproval(plan.Group, cur)
		}
		return nil
	}
	prompt := fmt.Sprintf("%s now grants:\n  %s\nApprove?", plan.Group, strings.Join(pending, "\n  "))
	if Confirm == nil || !Confirm(prompt) {
		return fmt.Errorf("%w: %s now grants %s; a person must run holt approve in a terminal in this checkout",
			ErrNotApproved, plan.Group, strings.Join(pending, ", "))
	}
	return writeApproval(plan.Group, cur)
}

// Approve is holt approve: it asks for whatever is pending in the checkout at dir.
func Approve(dir string) ([]string, error) {
	plan, err := Resolve(dir)
	if err != nil {
		return nil, err
	}
	pending, err := Pending(plan)
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	return pending, approve(plan)
}
