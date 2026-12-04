package gitwt

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

type Worktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch"` // empty when detached
	Main   bool   `json:"main"`
}

// Worktrees lists the repo's checkouts, main first, as git worktree list does.
func Worktrees(dir string) ([]Worktree, error) {
	out, err := git(dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("git worktree list: %w", err)
	}
	var list []Worktree
	for i, block := range strings.Split(strings.TrimSpace(out), "\n\n") {
		var wt Worktree
		bare := false
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				wt.Path = strings.TrimPrefix(line, "worktree ")
				if p, err := filepath.EvalSymlinks(wt.Path); err == nil {
					wt.Path = p
				}
			case strings.HasPrefix(line, "branch "):
				wt.Branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
			case line == "bare":
				bare = true
			}
		}
		if bare {
			continue
		}
		wt.Main = i == 0
		list = append(list, wt)
	}
	return list, nil
}

// AddWorktree checks out branch at path: an existing local branch, else one
// that git can track from a remote of the same name, else a new branch from base.
func AddWorktree(dir, path, branch, base string) error {
	args := []string{"worktree", "add", path, branch}
	if !hasRef(dir, "refs/heads/"+branch) && !remoteHas(dir, branch) {
		args = []string{"worktree", "add", "-b", branch, path}
		if base != "" {
			args = append(args, base)
		}
	}
	return gitLoud(dir, args...)
}

// RemoveWorktree removes the checkout at path; force also drops local changes.
func RemoveWorktree(dir, path string, force bool) error {
	args := []string{"worktree", "remove", path}
	if force {
		args = []string{"worktree", "remove", "--force", path}
	}
	return gitLoud(dir, args...)
}

// Dirty lists what git status reports in the checkout at path: changes and
// untracked files, which git worktree remove would refuse to delete.
func Dirty(path string) (string, error) {
	return git(path, "status", "--porcelain")
}

func hasRef(dir, ref string) bool {
	_, err := git(dir, "show-ref", "--verify", "--quiet", ref)
	return err == nil
}

func remoteHas(dir, branch string) bool {
	out, err := git(dir, "for-each-ref", "--format=%(refname)", "refs/remotes/*/"+branch)
	return err == nil && out != ""
}

func gitLoud(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %s", strings.Join(args[:2], " "), strings.TrimSpace(string(out)))
	}
	return nil
}
