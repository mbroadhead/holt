package orchestrator

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/workspace"
)

// Migrate moves the main checkout of dir's repo to dest (default: config.yml's
// clones for its origin), repairs its worktrees' links and points the
// registry's instances at the new path. ok sees the move before it happens
// and can refuse it. warnings name workspace files still naming the old path.
func Migrate(dir, dest string, ok func(from, to string) bool) (to string, warnings []string, err error) {
	id, err := gitwt.Identify(dir)
	if err != nil {
		return "", nil, err
	}
	from := id.MainRoot()
	if id.Bare || from == "" {
		return "", nil, errors.New("a bare repo moves as its whole folder: move it, then run git worktree repair in each worktree")
	}
	if dest == "" {
		host, owner, repo, err := gitwt.ParseRemote(gitwt.Origin(from))
		if err != nil {
			return "", nil, fmt.Errorf("origin %w: pass --path", err)
		}
		cfg, err := config.Load()
		if err != nil {
			return "", nil, err
		}
		if dest, err = cfg.ClonePath(host, owner, repo); err != nil {
			return "", nil, err
		}
	}
	if to, err = filepath.Abs(dest); err != nil {
		return "", nil, err
	}
	if to == from {
		return "", nil, fmt.Errorf("%s is already there", from)
	}
	if under(to, from) {
		return "", nil, fmt.Errorf("%s is inside %s", to, from)
	}
	if _, err := os.Stat(to); err == nil {
		return "", nil, fmt.Errorf("%s already exists", to)
	}

	// The instance names come from the project's; a new name would orphan them.
	m, err := manifest.Load(from)
	if err != nil {
		return "", nil, err
	}
	r, err := registry.Read()
	if err != nil {
		return "", nil, err
	}
	if m.Project == "" {
		was, err := defaultProject(id)
		if err != nil {
			return "", nil, err
		}
		will := gitwt.Identity{CommonDir: filepath.Join(to, ".git")}.DefaultProject()
		var orphans []string
		for name, inst := range r.Instances {
			if inst.Project == was && inst.Workspace == "" {
				orphans = append(orphans, name)
			}
		}
		if was != will && len(orphans) > 0 {
			slices.Sort(orphans)
			return "", nil, fmt.Errorf("the move renames project %s to %s, which would orphan %s: put project: %s in holt.yml first, or holt destroy them",
				was, will, strings.Join(orphans, ", "), was)
		}
	}
	var busy []string
	for name, inst := range r.Instances {
		if !touches(inst, from) {
			continue
		}
		alive := slices.ContainsFunc(inst.Procs, func(p registry.Proc) bool { return registry.Alive(p.Pid) })
		if inst.State == "up" || alive {
			busy = append(busy, name)
		}
	}
	if len(busy) > 0 {
		slices.Sort(busy)
		return "", nil, fmt.Errorf("%s still run from %s: holt down them first", strings.Join(busy, ", "), from)
	}
	if ok != nil && !ok(from, to) {
		return "", nil, errors.New("not moved")
	}

	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return "", nil, err
	}
	if err := os.Rename(from, to); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			return "", nil, fmt.Errorf("%s is on another disk than %s: holt only moves within one; copy it yourself", to, from)
		}
		return "", nil, err
	}
	if err := gitwt.Repair(to); err != nil {
		return to, nil, fmt.Errorf("moved to %s, but its worktrees' links were not repaired: %w; run git worktree repair there", to, err)
	}
	if err := registry.Update(func(r *registry.Registry) error {
		for _, inst := range r.Instances {
			inst.Root = moved(inst.Root, from, to)
			for k, mem := range inst.Members {
				mem.Checkout = moved(mem.Checkout, from, to)
				inst.Members[k] = mem
			}
		}
		return nil
	}); err != nil {
		return to, nil, fmt.Errorf("moved to %s, but the registry still names %s: %w", to, from, err)
	}

	all, err := workspace.All()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return to, []string{fmt.Sprintf("workspace files not checked: %v", err)}, nil
	}
	for _, ws := range all {
		for name, mem := range ws.Members {
			if mem.Path == from || under(mem.Path, from) {
				warnings = append(warnings, fmt.Sprintf("%s: member %s's path still names %s; change it to %s", ws.File, name, mem.Path, moved(mem.Path, from, to)))
			}
		}
	}
	slices.Sort(warnings)
	return to, warnings, nil
}

func under(p, dir string) bool { return strings.HasPrefix(p, dir+string(filepath.Separator)) }

func moved(p, from, to string) string {
	if p == from || under(p, from) {
		return to + p[len(from):]
	}
	return p
}

func touches(inst *registry.Instance, dir string) bool {
	if inst.Root == dir || under(inst.Root, dir) {
		return true
	}
	for _, mem := range inst.Members {
		if mem.Checkout == dir || under(mem.Checkout, dir) {
			return true
		}
	}
	return false
}
