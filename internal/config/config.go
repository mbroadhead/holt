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

	"github.com/mbroadhead/holt/internal/registry"
)

type Config struct {
	// More folders of workspace files, such as a team repo's; ~ and paths
	// relative to the config dir work.
	WorkspaceDirs []string `yaml:"workspace_dirs"`
	// Scenarios are folders of scenario files with their repos.yml, such as
	// a team repo's; read as workspace_dirs are.
	Scenarios []string `yaml:"scenarios"`
	// Worktrees is where holt wt new checks a branch out: a path relative to
	// the main checkout, ~/..., or absolute; {main} is the project's name,
	// {branch} the branch's slug. Default ../{main}-{branch}.
	Worktrees string `yaml:"worktrees"`
	GC        struct {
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

// WorktreePath is the worktrees template filled in for a main checkout, its
// project's name and a branch slug.
func (c Config) WorktreePath(main, project, branch string) string {
	t := c.Worktrees
	if t == "" {
		t = "../{main}-{branch}"
	}
	p := strings.NewReplacer("{main}", project, "{branch}", branch).Replace(t)
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[1:])
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(main, p)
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
