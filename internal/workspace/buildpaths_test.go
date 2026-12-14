package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Compose's short forms: extends as a service name, additional_contexts as a list.
func TestBuildPathsShortForms(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "app.yml")
	os.WriteFile(f, []byte(`services:
  web:
    build:
      context: ../web
      additional_contexts: ["shared=../shared", "base=docker-image://alpine"]
  api:
    build:
      context: ../api
      dockerfile: /abs/Dockerfile
      additional_contexts: {lib: ../lib}
  worker:
    extends: web
  jobs:
    extends: {service: web, file: other.yml}
`), 0o644)
	os.WriteFile(filepath.Join(dir, "other.yml"), []byte("services:\n  web:\n    build: ../other\n"), 0o644)
	paths, dynamic, err := buildPaths(f)
	if err != nil || dynamic {
		t.Fatal(err, dynamic)
	}
	up := filepath.Dir(dir)
	for _, want := range []string{filepath.Join(up, "web"), filepath.Join(up, "shared"), filepath.Join(up, "api"), filepath.Join(up, "lib"), filepath.Join(dir, "other.yml"), filepath.Join(up, "other"), "docker-image://alpine", "/abs/Dockerfile"} {
		if !slices.Contains(paths, want) {
			t.Errorf("missing %s in %v", want, paths)
		}
	}
}

// Bind mounts bring code in as builds do; named volumes are not paths.
func TestBuildPathsBindMounts(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "compose.yml")
	os.WriteFile(f, []byte(`services:
  web:
    image: alpine
    volumes:
      - ../scripts:/scripts:ro
      - pgdata:/var/lib/postgresql
      - /cache
      - {type: bind, source: ../lib, target: /lib}
      - {type: volume, source: other, target: /other}
`), 0o644)
	paths, dynamic, err := buildPaths(f)
	if err != nil || dynamic {
		t.Fatal(err, dynamic)
	}
	up := filepath.Dir(dir)
	if want := []string{filepath.Join(up, "scripts"), filepath.Join(up, "lib")}; !slices.Equal(paths, want) {
		t.Fatalf("got %v, want %v", paths, want)
	}
}

// Aliased items and named volumes that bind a host folder count as bind mounts.
func TestBuildPathsBindMountForms(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "compose.yml")
	os.WriteFile(f, []byte(`x-src: &src "../app:/app"
services:
  web:
    image: alpine
    volumes:
      - *src
      - tools:/tools
volumes:
  tools:
    driver: local
    driver_opts: {type: none, o: bind, device: ../tools}
  pgdata:
`), 0o644)
	paths, dynamic, err := buildPaths(f)
	if err != nil || dynamic {
		t.Fatal(err, dynamic)
	}
	up := filepath.Dir(dir)
	slices.Sort(paths)
	want := []string{filepath.Join(up, "app"), filepath.Join(up, "tools")}
	if !slices.Equal(paths, want) {
		t.Fatalf("got %v, want %v", paths, want)
	}
}

// A bind mount set by a variable, default or not, is dynamic: the source's own
// .env can set it to any path in the clone.
func TestBuildPathsBindMountVariables(t *testing.T) {
	for _, vol := range []string{
		"services: {web: {image: alpine, volumes: [\"${APP_SRC}:/app\"]}}",
		"services: {web: {image: alpine, volumes: [\"${APP_SRC:-./app}:/app\"]}}",
		"services: {web: {image: alpine, volumes: [\"$HOME/.aws:/root/.aws\"]}}",
		"services: {web: {image: alpine, volumes: [{type: bind, source: \"${LIB-../lib}\", target: /lib}]}}",
		"volumes: {tools: {driver_opts: {type: none, o: bind, device: \"${TOOLS:-../tools}\"}}}",
	} {
		f := filepath.Join(t.TempDir(), "compose.yml")
		os.WriteFile(f, []byte(vol+"\n"), 0o644)
		if _, dynamic, err := buildPaths(f); err != nil || !dynamic {
			t.Errorf("%s: dynamic %v, err %v", vol, dynamic, err)
		}
	}
}
