package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
)

// Source is one entry of workspace_dirs or scenarios: a local folder, or a
// git repo holt clones into its state dir and reads from there.
type Source struct {
	Path string // local
	Git  string // remote: a clone URL
	Ref  string // remote: branch, tag or commit; default the remote's HEAD
}

func (s *Source) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		s.Path = node.Value
		return nil
	}
	var r struct {
		Git string `yaml:"git"`
		Ref string `yaml:"ref"`
	}
	if err := node.Decode(&r); err != nil {
		return err
	}
	if r.Git == "" {
		return fmt.Errorf("line %d: a source is a folder, or { git: <url>, ref: <ref> }", node.Line)
	}
	s.Git, s.Ref = r.Git, r.Ref
	return nil
}

// Remote reports whether the source is a git URL.
func (s Source) Remote() bool { return s.Git != "" }

func (s Source) String() string {
	if !s.Remote() {
		return s.Path
	}
	if s.Ref != "" {
		return s.Git + "@" + s.Ref
	}
	return s.Git
}

// SourcesDir is where remote sources are cloned.
func SourcesDir() string { return filepath.Join(registry.StateDir(), "sources") }

// Dir is the folder the source's files are read from: a local one with ~
// and a path relative to the config dir resolved, or a remote one's clone,
// <state>/sources/<host>/<owner>/<repo>.
func (s Source) Dir() string {
	if !s.Remote() {
		p := home(s.Path)
		if !filepath.IsAbs(p) {
			p = filepath.Join(Dir(), p)
		}
		return p
	}
	if host, owner, repo, err := gitwt.ParseRemote(s.Git); err == nil {
		return filepath.Join(SourcesDir(), host, owner, repo)
	}
	sum := sha256.Sum256([]byte(s.Git)) // a local path or file:// URL
	return filepath.Join(SourcesDir(), "other", hex.EncodeToString(sum[:6]))
}

// ErrNotFetched is a remote source holt ws pull has never fetched.
var ErrNotFetched = errors.New("never fetched")

// Fetched is the commit a remote source's clone holds and when it was last
// fetched. holt up reads only this: it never reaches the network.
func (s Source) Fetched() (commit string, at time.Time, err error) {
	dir := s.Dir()
	fi, err := os.Stat(filepath.Join(dir, ".git", "FETCH_HEAD"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", time.Time{}, fmt.Errorf("source %s: %w: run holt ws pull", s, ErrNotFetched)
	}
	if err != nil {
		return "", time.Time{}, err
	}
	out, err := git(dir, "rev-parse", "HEAD")
	return out, fi.ModTime(), err
}

// Pull fetches the source's ref and checks it out, detached. A clone with
// local edits is refused, never merged: edit a local workspace_dirs folder,
// whose files win over a remote's of the same name.
func (s Source) Pull() (from, to string, err error) {
	dir := s.Dir()
	if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return "", "", err
		}
		// The developer's own git credentials; holt stores no token.
		if _, err := git("", "clone", "--quiet", "--no-checkout", s.Git, dir); err != nil {
			return "", "", err
		}
	} else {
		from, _ = git(dir, "rev-parse", "HEAD")
		if dirty, err := git(dir, "status", "--porcelain"); err != nil || dirty != "" {
			return "", "", fmt.Errorf("source %s: %s has local edits; holt never merges them: put edited files in a local workspace_dirs folder, then delete %s", s, dir, dir)
		}
	}
	ref := s.Ref
	if ref == "" {
		ref = "HEAD"
	}
	if _, err := git(dir, "fetch", "--quiet", "origin", ref); err != nil {
		return "", "", err
	}
	if _, err := git(dir, "checkout", "--quiet", "--detach", "FETCH_HEAD"); err != nil {
		return "", "", err
	}
	to, err = git(dir, "rev-parse", "HEAD")
	return from, to, err
}

func git(dir string, args ...string) (string, error) {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
