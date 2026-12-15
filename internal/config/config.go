// Package config reads holt's machine-wide settings, ~/.config/holt/config.yml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/registry"
)

type Config struct {
	// More folders of workspace files, such as a team repo's; ~ and paths
	// relative to the config dir work, and { git: <url>, ref: <ref> } is a
	// repo holt ws pull fetches.
	WorkspaceDirs []Source `yaml:"workspace_dirs"`
	// Scenarios are folders of scenario files with their repos.yml, such as
	// a team repo's; read as workspace_dirs are.
	Scenarios []Source `yaml:"scenarios"`
	// Repos overrides where a repos.yml entry is checked out on this machine.
	Repos map[string]struct {
		Path string `yaml:"path"`
	} `yaml:"repos"`
	// Worktrees is where holt wt new checks a branch out: a path relative to
	// the main checkout, ~/..., or absolute; {main} is the project's name,
	// {branch} the branch's slug, {host}, {owner} and {repo} come from the
	// origin remote. Default ../{main}-{branch}.
	Worktrees string `yaml:"worktrees"`
	// Clones is where holt clone puts a repo: ~/... or absolute, with
	// {host}, {owner} and {repo} from the URL. No default.
	Clones string `yaml:"clones"`
	// Registry is put before an image named without a /, as in holt run api:
	// ghcr.io/acme makes that ghcr.io/acme/api. Without it docker decides.
	Registry string `yaml:"registry"`
	GC       struct {
		Idle string `yaml:"idle"` // stop instances idle longer than this; default 12h
	} `yaml:"gc"`
}

// Dir is $HOLT_CONFIG_DIR, else $XDG_CONFIG_HOME/holt, else ~/.config/holt;
// holt-<setup> in place of holt for a named setup.
func Dir() string {
	if d := os.Getenv("HOLT_CONFIG_DIR"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, registry.DirName())
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", registry.DirName())
}

// Load reads config.yml; a missing file is the defaults. Unknown keys are rejected.
func Load() (Config, error) {
	var c Config
	file := filepath.Join(Dir(), "config.yml")
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return c, fmt.Errorf("%s: %w", file, err)
	}
	return c, nil
}

// Sources is every workspace_dirs and scenarios entry, local ones first, so
// a local file wins over a remote one of the same name.
func (c Config) Sources() []Source {
	var local, remote []Source
	for _, s := range append(append([]Source{}, c.WorkspaceDirs...), c.Scenarios...) {
		if s.Remote() {
			remote = append(remote, s)
		} else {
			local = append(local, s)
		}
	}
	return append(local, remote...)
}

// RepoPath is where this machine checks out a repos.yml entry, when
// config.yml's repos: says; "" otherwise.
func (c Config) RepoPath(name string) string {
	if p := home(c.Repos[name].Path); p != "" {
		if !filepath.IsAbs(p) {
			p = filepath.Join(Dir(), p) // as workspace_dirs resolves
		}
		return p
	}
	return ""
}

// WorktreePath is the worktrees template filled in for a main checkout, its
// project's name, a branch slug and its origin remote's URL ("" for none).
func (c Config) WorktreePath(main, project, branch, origin string) (string, error) {
	t := c.Worktrees
	if t == "" {
		t = "../{main}-{branch}"
	}
	var host, owner, repo string
	if strings.Contains(t, "{host}") || strings.Contains(t, "{owner}") || strings.Contains(t, "{repo}") {
		if origin == "" {
			return "", fmt.Errorf("worktrees: %q needs an origin remote; pass --path", t)
		}
		var err error
		if host, owner, repo, err = gitwt.ParseRemote(origin); err != nil {
			return "", fmt.Errorf("worktrees: origin %w; pass --path", err)
		}
	}
	p := home(strings.NewReplacer("{main}", project, "{branch}", branch, "{host}", host, "{owner}", owner, "{repo}", repo).Replace(t))
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	return filepath.Join(main, p), nil
}

// ClonePath is the clones template filled in for a repo's URL parts.
func (c Config) ClonePath(host, owner, repo string) (string, error) {
	if c.Clones == "" {
		return "", errors.New("set clones: in config.yml, such as ~/src/{host}/{owner}/{repo}, or pass --path")
	}
	p := home(strings.NewReplacer("{host}", host, "{owner}", owner, "{repo}", repo).Replace(c.Clones))
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("clones: %q is neither ~/... nor absolute", c.Clones)
	}
	return filepath.Clean(p), nil
}

// home expands a leading ~.
func home(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, p[1:])
	}
	return p
}

// Idle is gc.idle, default 12h.
func (c Config) Idle() (time.Duration, error) {
	if c.GC.Idle == "" {
		return 12 * time.Hour, nil
	}
	d, err := Duration(c.GC.Idle)
	if err != nil {
		return 0, fmt.Errorf("gc.idle: %w", err)
	}
	return d, nil
}

// Duration is time.ParseDuration plus whole days, as in 14d.
func Duration(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days < 0 {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("bad duration %q: use 12h, 90m or 14d", s)
	}
	return d, nil
}
