// Package gitwt finds which project and instance a checkout belongs to.
package gitwt

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Identity is what git says about one checkout.
type Identity struct {
	Root      string // top level of this checkout
	CommonDir string // the .git dir every worktree of the repo shares
	Main      bool   // the main checkout, not a linked worktree
	Bare      bool   // the repo is bare, as in ghq --clean-bare's repo/.git
	Branch    string
	mainRoot  string
}

// Identify reads the checkout that contains dir.
func Identify(dir string) (Identity, error) {
	root, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return Identity{}, fmt.Errorf("%s is not inside a git checkout: %w", dir, err)
	}
	common, err := git(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return Identity{}, err
	}
	branch, err := git(dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || branch == "HEAD" {
		// Detached or unborn: name it by commit, else by directory.
		if branch, err = git(dir, "rev-parse", "--short", "HEAD"); err != nil {
			branch = filepath.Base(root)
		}
	}
	root, _ = filepath.EvalSymlinks(root)
	common, _ = filepath.EvalSymlinks(common)
	bare, _ := git(common, "config", "--bool", "core.bare")
	main := mainRoot(common, bare == "true")
	return Identity{
		Root:      root,
		CommonDir: common,
		Main:      main != "" && root == main,
		Bare:      bare == "true",
		Branch:    branch,
		mainRoot:  main,
	}, nil
}

// layoutDirs are folder names that say where a checkout sits, not which
// repo it is: in <repo>/checkouts/main the project is <repo>.
var layoutDirs = map[string]bool{"main": true, "master": true, "checkouts": true, "worktrees": true}

// DefaultProject is the main checkout's directory name, the same from every
// worktree, skipping up past layout folders such as checkouts/main.
func (id Identity) DefaultProject() string {
	// A bare repo (foo.git) or a submodule (.git/modules/foo) is named by
	// its own folder; .git, or a hidden .bare, by the one around it.
	if b := filepath.Base(id.CommonDir); !strings.HasPrefix(b, ".") {
		return Slug(strings.TrimSuffix(b, ".git"))
	}
	return id.LegacyProject()
}

// LegacyProject is what DefaultProject was before bare repos and submodules
// were named by their own folder: the folder around CommonDir. Instances
// made under it keep it (orchestrator's defaultProject).
func (id Identity) LegacyProject() string {
	return projectName(filepath.Dir(id.CommonDir))
}

func projectName(dir string) string {
	for layoutDirs[filepath.Base(dir)] && filepath.Dir(dir) != dir {
		dir = filepath.Dir(dir)
	}
	return Slug(filepath.Base(dir))
}

// Instance is <project> for the main checkout and <project>-<branch> for others.
func (id Identity) Instance(project string) string {
	if id.Main {
		return project
	}
	return project + "-" + Slug(id.Branch)
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slug makes a name safe for Compose project names, hostnames and database names.
func Slug(s string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

func git(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

// CheckRef refuses a ref git would read as something else: an option
// (-...), or a refspec (+src:dst, which git fetch would use to overwrite
// local branches).
func CheckRef(ref string) error {
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "+") || strings.ContainsAny(ref, ": \t\n") {
		return fmt.Errorf("ref %q must be a branch, tag or commit: no leading - or +, no : or spaces", ref)
	}
	return nil
}
