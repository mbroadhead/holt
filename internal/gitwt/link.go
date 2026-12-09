package gitwt

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// MainRoot is the main checkout's directory: in a bare repo, the worktree
// on the repo's default branch (its HEAD), else "" when there is none.
func (id Identity) MainRoot() string { return id.mainRoot }

func mainRoot(common string, bare bool) string {
	if !bare {
		if filepath.Base(common) != ".git" {
			return ""
		}
		return filepath.Dir(common)
	}
	list, _ := Worktrees(common)
	for _, wt := range list {
		if wt.Main {
			return wt.Path
		}
	}
	return ""
}

// LinkFiles symlinks into a worktree the files the main checkout has and git
// does not carry (config/master.key, .env.local). Patterns are globs relative
// to the checkout. A path the worktree already has is left alone, so a
// worktree can keep its own copy. Returns the paths it linked.
func LinkFiles(mainRoot, root string, patterns []string) ([]string, error) {
	if mainRoot == "" || mainRoot == root {
		return nil, nil
	}
	if err := CheckPatterns(patterns); err != nil {
		return nil, err
	}
	var linked []string
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(filepath.Join(mainRoot, pattern)) // patterns checked above
		sort.Strings(matches)
		for _, src := range matches {
			rel, err := filepath.Rel(mainRoot, src)
			if err != nil || escapes(rel) {
				continue
			}
			dst := filepath.Join(root, rel)
			if _, err := os.Lstat(dst); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return linked, err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return linked, err
			}
			if err := os.Symlink(src, dst); err != nil {
				return linked, err
			}
			linked = append(linked, rel)
		}
	}
	return linked, nil
}

// CheckPatterns rejects globs that are absolute, leave the checkout, or do not parse.
func CheckPatterns(patterns []string) error {
	for _, p := range patterns {
		if filepath.IsAbs(p) || escapes(p) {
			return fmt.Errorf("link_files: %q must be a path inside the checkout", p)
		}
		if _, err := filepath.Match(p, ""); err != nil {
			return fmt.Errorf("link_files: %q: %w", p, err)
		}
	}
	return nil
}

func escapes(p string) bool {
	p = filepath.Clean(p)
	return p == ".." || strings.HasPrefix(p, ".."+string(filepath.Separator))
}
