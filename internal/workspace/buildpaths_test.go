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
	paths, dynamic := buildPaths(f, filepath.Dir(f), "", nil)
	if dynamic {
		t.Fatal(dynamic)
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
	paths, dynamic := buildPaths(f, filepath.Dir(f), "", nil)
	if dynamic {
		t.Fatal(dynamic)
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
	paths, dynamic := buildPaths(f, filepath.Dir(f), "", nil)
	if dynamic {
		t.Fatal(dynamic)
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
		if _, dynamic := buildPaths(f, filepath.Dir(f), "", nil); !dynamic {
			t.Errorf("%s: dynamic %v", vol, dynamic)
		}
	}
}

// Paths resolve as compose resolves them (checked with docker compose config):
// a later -f file's from the first file's folder, extends' file from the
// referring base and its own paths from its folder, an include list from its
// first file's folder, and an include's project_directory.
func TestBuildPathsComposeBases(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	a := filepath.Join(root, "a")
	for _, d := range []string{"overrides", "sub", "inc", "inc2"} {
		os.MkdirAll(filepath.Join(a, d), 0o755)
	}
	write := func(rel, body string) { os.WriteFile(filepath.Join(a, rel), []byte(body), 0o644) }
	write("compose.yml", "services: {one: {build: ./one}}\n")
	write("overrides/dev.yml", `services:
  two: {build: ../worker}
  three: {extends: {file: sub/base.yml, service: base}}
include:
  - path: [inc/i.yml, inc2/j.yml]
  - path: inc/k.yml
    project_directory: ../b
`)
	write("sub/base.yml", "services: {base: {build: ./ctx}}\n")
	write("inc/i.yml", "services: {five: {build: ./c5}}\n")
	write("inc2/j.yml", "services: {six: {build: ./c6}}\n")
	write("inc/k.yml", "services: {seven: {build: ./c7}}\n")
	paths, dynamic := buildPaths(filepath.Join(a, "overrides/dev.yml"), a, "", nil)
	if dynamic {
		t.Fatal(dynamic)
	}
	for _, want := range []string{filepath.Join(root, "worker"), filepath.Join(a, "sub", "ctx"), filepath.Join(a, "inc", "c6"), filepath.Join(root, "b", "c7")} {
		if !slices.Contains(paths, want) {
			t.Errorf("missing %s in %v", want, paths)
		}
	}
	for _, wrong := range []string{filepath.Join(a, "worker"), filepath.Join(a, "inc2", "c6"), filepath.Join(a, "inc", "c7")} {
		if slices.Contains(paths, wrong) {
			t.Errorf("%s is not where compose builds from: %v", wrong, paths)
		}
	}
	write("overrides/dev.yml", "include: [{path: inc/i.yml, project_directory: \"${PD}\"}]\n")
	if _, dynamic := buildPaths(filepath.Join(a, "overrides/dev.yml"), a, "", nil); !dynamic {
		t.Errorf("project_directory from a variable: dynamic %v", dynamic)
	}
}

// Config and secret files are mounted into services, and an include's env
// file interpolates what it includes: each is pinned.
func TestBuildPathsConfigsSecretsIncludeEnv(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	a := filepath.Join(root, "compose")
	os.MkdirAll(a, 0o755)
	os.MkdirAll(filepath.Join(root, "shared"), 0o755)
	os.WriteFile(filepath.Join(root, "shared", "compose.yml"), []byte("services: {app: {image: \"${APP_IMAGE}\"}}\n"), 0o644)
	f := filepath.Join(a, "compose.yml")
	os.WriteFile(f, []byte(`include:
  - ../shared/compose.yml
  - {path: ../shared/compose.yml, env_file: [../other.env]}
configs: {entry: {file: ../scripts/entry.sh}}
secrets: {key: {file: ../secrets/key}, env: {environment: KEY}}
`), 0o644)
	paths, dynamic := buildPaths(f, a, "", nil)
	if dynamic {
		t.Fatal(dynamic)
	}
	for _, want := range []string{"scripts/entry.sh", "secrets/key", "shared/.env", "other.env"} {
		if !slices.Contains(paths, filepath.Join(root, want)) {
			t.Errorf("missing %s in %v", want, paths)
		}
	}
}

// holt's own variables pin to a place: HOLT_WORKSPACE_DIR is the workspace's
// folder, and a member's checkout is its code. Defaults and .. stay dynamic.
func TestBuildPathsHoltVars(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "compose.yml")
	os.WriteFile(f, []byte(`services:
  app:
    build:
      context: ${HOLT_CHECKOUT_ACHSITE}
      dockerfile: ${HOLT_WORKSPACE_DIR}/ach/web/Dockerfile
    volumes:
      - ${HOLT_CHECKOUT_ACHSITE}:/var/www/html
      - $HOLT_CHECKOUT_ACHSITE/deploy:/deploy:ro
      - $HOLT_WORKSPACE_DIR/seed:/seed:ro
`), 0o644)
	members := map[string]string{"HOLT_CHECKOUT_ACHSITE": "/src/achsite"}
	paths, dynamic := buildPaths(f, dir, "/ws", members)
	if dynamic {
		t.Fatal(dynamic)
	}
	// A member's checkout is named by its path: a pull moving it asks again.
	if want := []string{"/src/achsite", "/src/achsite/deploy", "/ws/ach/web/Dockerfile", "/ws/seed"}; !slices.Equal(slices.Compact(slices.Sorted(slices.Values(paths))), want) {
		t.Errorf("got %v, want %v", paths, want)
	}
	// HOLT_CHECKOUT_DATA names no member: a .env the source ships can set it.
	for _, v := range []string{"${HOLT_CHECKOUT_ACHSITE:-./x}", "${HOLT_CHECKOUT_ACHSITE}/../x", "${HOLT_WORKSPACE_DIR}/ach/../../../home/u/.ssh", "${HOLT_CHECKOUT_DATA}", "${HOLT_OTHER}", "${HOLT_WORKSPACE_DIR}${X}", "$${HOLT_WORKSPACE_DIR}"} {
		os.WriteFile(f, []byte("services:\n  app:\n    volumes: [\""+v+":/x\"]\n"), 0o644)
		if _, dynamic := buildPaths(f, dir, "/ws", members); !dynamic {
			t.Errorf("%s: dynamic %v", v, dynamic)
		}
	}
	// A dockerfile's .. out of a member's context, which joining would clean away.
	os.WriteFile(f, []byte("services:\n  app:\n    build: {context: \"${HOLT_CHECKOUT_ACHSITE}\", dockerfile: ../../x/Dockerfile}\n"), 0o644)
	if _, dynamic := buildPaths(f, dir, "/ws", members); !dynamic {
		t.Errorf("dockerfile out of a member: dynamic %v", dynamic)
	}
	// A dockerfile's own variable followed by .., which joining a plain context would clean away.
	for _, df := range []string{"${HOLT_WORKSPACE_DIR}/../other-repo/Dockerfile", "${HOLT_CHECKOUT_ACHSITE}/../../x"} {
		os.WriteFile(f, []byte("services:\n  app:\n    build: {context: ., dockerfile: \""+df+"\"}\n"), 0o644)
		if _, dynamic := buildPaths(f, dir, "/ws", members); !dynamic {
			t.Errorf("%s: dynamic %v", df, dynamic)
		}
	}
}

// An include list starting with a member's file resolves the rest from the
// member's folder: a path inside it is the member's, and one out of it is
// dynamic, as holt up can run the member from a folder at another depth. A
// member file read from any other folder resolves its paths into the source,
// unread, so it is dynamic.
func TestBuildPathsMemberInclude(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	src, mem := filepath.Join(dir, "src"), filepath.Join(dir, "mem")
	os.MkdirAll(filepath.Join(src, "env"), 0o755)
	os.MkdirAll(filepath.Join(src, "extra"), 0o755)
	os.MkdirAll(mem, 0o755)
	f := filepath.Join(src, "env/compose.yml")
	os.WriteFile(filepath.Join(src, "env/over.yml"), []byte("services: {a: {build: ./app}}\n"), 0o644)
	os.WriteFile(filepath.Join(src, "extra/o.yml"), []byte("services: {a: {build: ./app}}\n"), 0o644)
	os.WriteFile(filepath.Join(src, "env/out.yml"), []byte("services: {a: {build: ../../.local/state/holt/sources/x}}\n"), 0o644)
	os.WriteFile(filepath.Join(src, "env/inc.yml"), []byte("include: [./more.yml]\n"), 0o644)
	members := map[string]string{"HOLT_CHECKOUT_WEB": mem}
	for inc, want := range map[string][]string{
		`[{path: ["${HOLT_CHECKOUT_WEB}/c.yml", ./over.yml]}]`:     {filepath.Join(mem, "app"), mem + "/c.yml", filepath.Join(src, "env/over.yml")},
		`[{path: ["${HOLT_CHECKOUT_WEB}/c.yml", ../extra/o.yml]}]`: {filepath.Join(mem, "app"), mem + "/c.yml", filepath.Join(src, "extra/o.yml")},
		`["${HOLT_CHECKOUT_WEB}/c.yml"]`:                           {mem + "/c.yml"},
	} {
		os.WriteFile(f, []byte("include: "+inc+"\n"), 0o644)
		paths, dynamic := buildPaths(f, filepath.Dir(f), "/ws", members)
		if dynamic {
			t.Fatal(inc, dynamic)
		}
		if got := slices.Sorted(slices.Values(paths)); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", inc, got, want)
		}
	}
	for _, inc := range []string{
		`[{path: "${HOLT_CHECKOUT_WEB}/c.yml", project_directory: ../evil}]`,
		`[{path: [./over.yml, "${HOLT_CHECKOUT_WEB}/c.yml"]}]`,
		`[{path: ["${HOLT_CHECKOUT_WEB}/c.yml", ./out.yml]}]`,
		`[{path: ["${HOLT_CHECKOUT_WEB}/c.yml", ./inc.yml]}]`,
	} {
		os.WriteFile(f, []byte("include: "+inc+"\n"), 0o644)
		if _, dynamic := buildPaths(f, filepath.Dir(f), "/ws", members); !dynamic {
			t.Errorf("%s: dynamic %v", inc, dynamic)
		}
	}
}

// A mapping-form include with no project_directory, in a file read from a
// member's folder, pins only its paths: an empty project_directory is not a
// relative one.
func TestBuildPathsMemberIncludeWithoutProjectDir(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	src, mem, ws := filepath.Join(dir, "src"), filepath.Join(dir, "mem"), filepath.Join(dir, "ws")
	for _, d := range []string{src, mem, ws} {
		os.MkdirAll(d, 0o755)
	}
	f := filepath.Join(src, "compose.yml")
	os.WriteFile(f, []byte("include:\n  - path: [\"${HOLT_CHECKOUT_WEB}/c.yml\", ./over.yml]\n"), 0o644)
	os.WriteFile(filepath.Join(src, "over.yml"), []byte("include:\n  - path: \"${HOLT_WORKSPACE_DIR}/shared.yml\"\n"), 0o644)
	os.WriteFile(filepath.Join(mem, "c.yml"), []byte("services: {}\n"), 0o644)
	os.WriteFile(filepath.Join(ws, "shared.yml"), []byte("services: {}\n"), 0o644)
	if _, dynamic := buildPaths(f, src, ws, map[string]string{"HOLT_CHECKOUT_WEB": mem}); dynamic {
		t.Fatalf("dynamic %v", dynamic)
	}
}

// An additional context with a default holds a ':' as name:tag does, but is a
// path compose interpolates: dynamic, not taken for an image.
func TestBuildPathsInterpolatedAdditionalContext(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "compose.yml")
	os.WriteFile(f, []byte(`services:
  web:
    build:
      context: .
      additional_contexts: {lib: "${LIB:-../lib}"}
`), 0o644)
	_, dynamic := buildPaths(f, dir, "", nil)
	if !dynamic {
		t.Fatal(dynamic)
	}
}

// A file holt cannot read or parse pins the whole source instead of failing
// Load, which would fail every workspace's resolution.
func TestBuildPathsUnreadable(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	os.WriteFile(filepath.Join(dir, "bad.yml"), []byte("services: [1]\n"), 0o644)
	for _, inc := range []string{"/no/such/compose.yml", "bad.yml"} {
		f := filepath.Join(dir, "compose.yml")
		os.WriteFile(f, []byte("include: ["+inc+"]\n"), 0o644)
		if _, dynamic := buildPaths(f, dir, "", nil); !dynamic {
			t.Errorf("include %s: not dynamic", inc)
		}
	}
}

// An alias stands for what it names: build, extends and additional_contexts by alias are followed.
func TestBuildPathsAliases(t *testing.T) {
	up, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(up, "app")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(up, "base.yml"), []byte("services: {x: {image: alpine}}\n"), 0o644)
	f := filepath.Join(dir, "compose.yml")
	os.WriteFile(f, []byte(`x-b: &b {context: ../lib, additional_contexts: &a {more: ../more}}
x-e: &e {file: ../base.yml, service: x}
x-p: &p ../extra
services:
  web: {build: *b}
  api: {extends: *e}
  job: {build: {context: ., additional_contexts: *a}}
  cron: {build: {context: ., additional_contexts: {x: *p}}}
`), 0o644)
	paths, dynamic := buildPaths(f, dir, "", nil)
	if dynamic {
		t.Fatal("dynamic")
	}
	for _, want := range []string{filepath.Join(up, "lib"), filepath.Join(up, "more"), filepath.Join(up, "base.yml"), filepath.Join(up, "extra")} {
		if !slices.Contains(paths, want) {
			t.Errorf("missing %s in %v", want, paths)
		}
	}
}

// A service's env and label files, in each form, are read from outside the
// compose file's folder too: they set the container's environment.
func TestBuildPathsServiceEnvFiles(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	a := filepath.Join(root, "infra")
	os.MkdirAll(a, 0o755)
	f := filepath.Join(a, "compose.yml")
	os.WriteFile(f, []byte(`services:
  api: {image: node:20, env_file: ../shared.env, label_file: ../labels}
  web: {image: node:20, env_file: [../web.env, {path: ../opt.env, required: false}]}
`), 0o644)
	paths, dynamic := buildPaths(f, a, "", nil)
	if dynamic {
		t.Fatal(dynamic)
	}
	for _, want := range []string{"shared.env", "labels", "web.env", "opt.env"} {
		if !slices.Contains(paths, filepath.Join(root, want)) {
			t.Errorf("missing %s in %v", want, paths)
		}
	}
}
