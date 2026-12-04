package catalog

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	builtin "github.com/mbroadhead/holt/catalog"
)

// Preset is a stack template: what a project of one kind needs.
type Preset struct {
	Name   string `yaml:"name"`
	Detect struct {
		AnyFileMatches map[string]string `yaml:"any_file_matches"` // file -> regexp
	} `yaml:"detect"`
	Services  []string            `yaml:"services"`
	EnvDrop   []string            `yaml:"env_drop"`
	Env       map[string]string   `yaml:"env"` // templated like a service's env
	Processes map[string]Process  `yaml:"processes"`
	Hooks     map[string][]string `yaml:"hooks"`
	LinkFiles []string            `yaml:"link_files"`
}

type Process struct {
	Cmd string `yaml:"cmd"`
}

// HookNames are the lifecycle points a hook can run at.
var HookNames = []string{"after_create", "before_up", "after_up", "before_down", "before_destroy"}

// GetPreset returns the built-in preset name.
// shortcut: built-ins only; ~/.config/holt/presets overrides come with the Breadth milestone.
func GetPreset(name string) (Preset, error) {
	data, err := builtin.FS.ReadFile("presets/" + name + ".yml")
	if err != nil {
		return Preset{}, fmt.Errorf("no preset %q (have: %s)", name, strings.Join(PresetNames(), ", "))
	}
	var p Preset
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return Preset{}, fmt.Errorf("preset %s: %w", name, err)
	}
	return p, nil
}

func PresetNames() []string {
	entries, _ := builtin.FS.ReadDir("presets")
	var names []string
	for _, e := range entries {
		names = append(names, strings.TrimSuffix(e.Name(), ".yml"))
	}
	sort.Strings(names)
	return names
}

// Detect returns the first preset, by name, whose rule matches root, or "".
func Detect(root string) (string, error) {
	for _, name := range PresetNames() {
		p, err := GetPreset(name)
		if err != nil {
			return "", err
		}
		for file, pattern := range p.Detect.AnyFileMatches {
			data, err := os.ReadFile(filepath.Join(root, file))
			if err != nil {
				continue
			}
			re, err := regexp.Compile("(?m)" + pattern)
			if err != nil {
				return "", fmt.Errorf("preset %s detect %s: %w", name, file, err)
			}
			if re.Match(data) {
				return name, nil
			}
		}
	}
	return "", nil
}
