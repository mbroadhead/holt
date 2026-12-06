package catalog

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUserOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOLT_CONFIG_DIR", dir)
	os.MkdirAll(filepath.Join(dir, "services"), 0o755)
	os.MkdirAll(filepath.Join(dir, "presets"), 0o755)
	os.WriteFile(filepath.Join(dir, "services", "redis.yml"), []byte("name: redis\nversions: [\"8\"]\ndefault_version: \"8\"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "services", "memcached.yml"), []byte("name: memcached\nversions: [\"1\"]\ndefault_version: \"1\"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "presets", "phoenix.yml"), []byte("name: phoenix\ndetect:\n  any_file_matches: { mix.exs: \":phoenix\" }\n"), 0o644)
	if s, err := Get("redis"); err != nil || s.DefaultVersion != "8" {
		t.Fatalf("user redis did not shadow the built-in: %+v %v", s, err)
	}
	if !slices.Contains(Names(), "memcached") || !slices.Contains(Names(), "postgres") {
		t.Fatalf("names %v", Names())
	}
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "mix.exs"), []byte("{:phoenix, \"~> 1.7\"}"), 0o644)
	if got, err := Detect(root); err != nil || got != "phoenix" {
		t.Fatalf("detect %q %v", got, err)
	}
	os.WriteFile(filepath.Join(dir, "services", "bad.yml"), []byte("name: other\n"), 0o644)
	if _, err := Get("bad"); err == nil {
		t.Fatal("mismatched name accepted")
	}
	os.WriteFile(filepath.Join(dir, "services", "typo.yml"), []byte("name: typo\nversoins: []\n"), 0o644)
	if _, err := Get("typo"); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestBuiltinPresetsDetect(t *testing.T) {
	t.Setenv("HOLT_CONFIG_DIR", t.TempDir())
	for file, want := range map[string]string{
		"manage.py":        "#!/usr/bin/env python\nos.environ.setdefault('DJANGO_SETTINGS_MODULE', 'site.settings')\nfrom django.core.management import execute_from_command_line\n",
		"pyproject.toml":   "[project]\ndependencies = [\"fastapi>=0.110\", \"uvicorn\"]\n",
		"requirements.txt": "uvicorn\nFastAPI==0.115\n",
		"cpanfile":         "requires 'Mojolicious', '9.0';\n",
		"Gemfile":          "gem \"rails\", \"~> 8.0\"\n",
	} {
		root := t.TempDir()
		os.WriteFile(filepath.Join(root, file), []byte(want), 0o644)
		got, err := Detect(root)
		exp := map[string]string{"manage.py": "django", "pyproject.toml": "fastapi", "requirements.txt": "fastapi", "cpanfile": "perl-mojo", "Gemfile": "rails"}[file]
		if err != nil || got != exp {
			t.Errorf("%s: got %q %v, want %s", file, got, err, exp)
		}
	}
	for _, name := range PresetNames() {
		p, err := GetPreset(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, svc := range p.Services {
			if _, err := Get(svc); err != nil {
				t.Errorf("preset %s: %v", name, err)
			}
		}
	}
	for _, name := range Names() {
		if _, err := Get(name); err != nil {
			t.Errorf("service %s: %v", name, err)
		}
	}
}
