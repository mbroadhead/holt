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
	// git would read either as an option: --upload-pack=<cmd> runs a command.
	if strings.HasPrefix(r.Git, "-") {
		return fmt.Errorf("line %d: git must not start with -", node.Line)
	}
	if err := gitwt.CheckRef(r.Ref); err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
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
	var dir string
	if host, owner, repo, err := gitwt.ParseRemote(s.Git); err == nil {
		dir = filepath.Join(SourcesDir(), host, owner, repo)
	} else {
		sum := sha256.Sum256([]byte(s.Git)) // a local path or file:// URL
		dir = filepath.Join(SourcesDir(), "other", hex.EncodeToString(sum[:6]))
	}
	if s.Ref != "" {
		dir += "@" + strings.ReplaceAll(s.Ref, "/", "_") // one URL at two refs: a clone each
	}
	return dir
}

// pulled marks a clone whose last pull checked its ref out completely; its
// time is the fetch time, and it holds the ref, so two refs that Dir maps
// to one folder (a/b and a_b) are caught rather than read for each other.
// A marker from before it held the ref is empty.
func (s Source) pulled() string { return filepath.Join(s.Dir(), ".git", "holt-pulled") }

func (s Source) marker() string { return "ref: " + s.Ref + "\n" }

// shared is the error for a clone another ref of the same URL pulled last,
// nil when the marker is this ref's or predates refs in markers.
func (s Source) shared() error {
	data, err := os.ReadFile(s.pulled())
	if err != nil || len(data) == 0 || string(data) == s.marker() {
		return nil
	}
	other := strings.TrimSpace(strings.TrimPrefix(string(data), "ref:"))
	if other == "" {
		other = "the remote's HEAD"
	}
	return fmt.Errorf("source %s: its clone %s holds %s, another ref that names the same folder; give one of them a ref whose name differs by more than / and _", s, s.Dir(), other)
}

// ErrNotFetched is a remote source holt ws pull has never fetched.
var ErrNotFetched = errors.New("never fetched")

// Fetched is the commit a remote source's clone holds and when it was last
// fetched. holt up reads only this: it never reaches the network.
func (s Source) Fetched() (commit string, at time.Time, err error) {
	dir := s.Dir()
	fi, err := os.Stat(s.pulled())
	if errors.Is(err, fs.ErrNotExist) {
		return "", time.Time{}, fmt.Errorf("source %s: %w: run holt ws pull", s, ErrNotFetched)
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if err := s.shared(); err != nil {
		return "", time.Time{}, err
	}
	// What holt approved is the fetched commit; an edit in the clone would run unapproved.
	if dirty, err := git(dir, "status", "--porcelain"); err != nil || dirty != "" {
		return "", time.Time{}, fmt.Errorf("source %s: %s has local edits, which holt does not run: undo them with git -C %s checkout -- . && git -C %s clean -fd, and edit a local workspace_dirs folder instead", s, dir, dir, dir)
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
		if _, err := git("", "clone", "--quiet", "--no-checkout", "--", s.Git, dir); err != nil {
			return "", "", err
		}
	} else {
		if _, err := os.Stat(s.pulled()); err == nil { // else a first pull that failed: nothing checked out yet
			if err := s.shared(); err != nil {
				return "", "", err
			}
			from, _ = git(dir, "rev-parse", "HEAD")
			if dirty, err := git(dir, "status", "--porcelain"); err != nil || dirty != "" {
				return "", "", fmt.Errorf("source %s: %s has local edits; holt never merges them: put edited files in a local workspace_dirs folder, then delete %s", s, dir, dir)
			}
		}
		// One repo by another URL (ssh for https, say) shares the clone: fetch
		// from the URL the config names now, not the one it was cloned from.
		if origin, err := git(dir, "remote", "get-url", "origin"); err != nil || origin != s.Git {
			if _, err := git(dir, "remote", "set-url", "origin", s.Git); err != nil {
				return "", "", err
			}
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
	if to, err = git(dir, "rev-parse", "HEAD"); err != nil {
		return "", "", err
	}
	return from, to, os.WriteFile(s.pulled(), []byte(s.marker()), 0o600)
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
