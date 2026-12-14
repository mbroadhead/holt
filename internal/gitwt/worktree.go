package gitwt

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

type Worktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch"` // empty when detached
	Main   bool   `json:"main"`
	Locked bool   `json:"locked,omitempty"`
}

// Worktrees lists the repo's checkouts, main first, as git worktree list does.
// A bare repo's main is the worktree on its default branch (the repo's HEAD).
func Worktrees(dir string) ([]Worktree, error) {
	out, err := git(dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("git worktree list: %w", err)
	}
	var list []Worktree
	head, bareRepo := "", false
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
			case line == "locked" || strings.HasPrefix(line, "locked "):
				wt.Locked = true
			}
		}
		if bare {
			bareRepo = true
			head, _ = git(wt.Path, "symbolic-ref", "--short", "HEAD")
			continue
		}
		if bareRepo {
			if wt.Main = head != "" && wt.Branch == head; wt.Main {
				head = "" // one main
			}
		} else {
			wt.Main = i == 0
		}
		list = append(list, wt)
	}
	slices.SortStableFunc(list, func(a, b Worktree) int { // main first, as in a non-bare repo
		return cmp.Compare(btoi(b.Main), btoi(a.Main))
	})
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

// Unremovable says why git worktree remove would refuse the worktree,
// checked before anything else is deleted: it is locked (single --force
// refuses that too), or, without force, has submodules checked out. Empty
// when it would not.
func Unremovable(wt Worktree, force bool) string {
	if wt.Locked {
		return "it is locked: git worktree unlock " + wt.Path + " first"
	}
	if force {
		return ""
	}
	out, _ := git(wt.Path, "submodule", "status")
	for _, line := range strings.Split(out, "\n") {
		if line != "" && !strings.HasPrefix(line, "-") { // - is a submodule not checked out
			return "it has submodules checked out, which git worktree remove refuses without --force: deinit them first (git -C " + wt.Path + " submodule deinit --all), or pass --force"
		}
	}
	return ""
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

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Repair relinks a moved main checkout and its worktrees.
func Repair(dir string) error { return gitLoud(dir, "worktree", "repair") }

// ErrTracked says git already tracks the file Exclude was asked to keep out:
// an exclude cannot untrack it, so it is committed with every change.
var ErrTracked = errors.New("tracked by git")

// Exclude adds pattern to the repo's .git/info/exclude, shared by every
// worktree and never committed, unless git already ignores it there or
// elsewhere (.gitignore, a global excludes file). ErrTracked when dir holds
// a tracked file of that name; the exclude is still written, for after it
// is untracked.
func Exclude(dir, pattern string) error {
	if err := exclude(dir, pattern); err != nil {
		return err
	}
	if out, err := git(dir, "ls-files", "--", pattern); err == nil && out != "" {
		return ErrTracked
	}
	return nil
}

func exclude(dir, pattern string) error {
	common, err := git(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	file := filepath.Join(common, "info", "exclude")
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == pattern {
			return nil
		}
	}
	if _, err := git(dir, "check-ignore", "-q", pattern); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		f.WriteString("\n")
	}
	_, err = f.WriteString("# added by holt: personal overrides and secrets\n" + pattern + "\n")
	return err
}
