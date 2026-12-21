package compose

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/driver"
)

func TestRenderMountsSecretsByPathOnly(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "API_KEY")
	os.WriteFile(key, []byte("s3cr3t-value"), 0o644)
	inst, spec := shopSpec(nil)
	spec.Secrets = map[string]driver.Delivery{
		"api":     {Files: map[string]string{"API_KEY": key}},
		"missing": {Files: map[string]string{"API_KEY": key}}, // in a profile left off
	}
	out, err := Render(inst, spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "s3cr3t-value") {
		t.Fatal("a value is in compose.yml")
	}
	doc := renderDoc(t, inst, spec)
	top := doc["secrets"].(map[string]any)
	if top["holt-API_KEY"].(map[string]any)["file"] != key {
		t.Fatalf("top-level secrets %v", top)
	}
	api := svcOf(doc, "api")
	refs := api["secrets"].([]any)
	if len(refs) != 1 || refs[0].(map[string]any)["target"] != "/run/holt/secrets/API_KEY" || refs[0].(map[string]any)["source"] != "holt-API_KEY" {
		t.Fatalf("secrets %v", refs)
	}
	env := api["environment"].(map[string]any)
	if env["API_KEY_FILE"] != "/run/holt/secrets/API_KEY" || env["SSL_CERT_FILE"] != "/own.pem" {
		t.Fatalf("env %v", env)
	}
	if _, ok := env["API_KEY"]; ok {
		t.Fatal("a value is in the env")
	}
	if svcOf(doc, "mock")["secrets"] != nil {
		t.Fatal("mock got api's secrets")
	}
	if _, ok := doc["services"].(map[string]any)["missing"]; ok {
		t.Fatal("a delivery made a service")
	}
}

func TestSecretsEnvWrapsTheEntrypoint(t *testing.T) {
	inst, spec := shopSpec(nil)
	spec.Secrets = map[string]driver.Delivery{"api": {Files: map[string]string{"API_KEY": "/state/API_KEY"}, Env: true}}
	doc, err := buildDoc(inst, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	svcOf(doc, "api")["command"] = []any{"serve"}
	wrap := map[string][]string{"api": {"/entry.sh", "serve"}}
	if err := applySecrets(doc, spec.Secrets, wrap, "/usr/local/bin/holt"); err != nil {
		t.Fatal(err)
	}
	api := svcOf(doc, "api")
	ep := toStrings(api["entrypoint"])
	if !slices.Equal(ep, []string{"/run/holt/holt", "__env-exec", "--", "/entry.sh", "serve"}) {
		t.Fatalf("entrypoint %v", ep)
	}
	if _, ok := api["command"]; ok {
		t.Fatal("command left beside the entrypoint, so it would run twice")
	}
	vols := api["volumes"].([]any)
	if v := vols[len(vols)-1].(map[string]any); v["source"] != "/usr/local/bin/holt" || v["target"] != "/run/holt/holt" || v["read_only"] != true {
		t.Fatalf("holt's binary mount %v", v)
	}
	// Render alone, which never wraps, keeps the entrypoint and gives files.
	inst, spec = shopSpec(nil)
	spec.Secrets = map[string]driver.Delivery{"api": {Files: map[string]string{"API_KEY": "/state/API_KEY"}, Env: true}}
	doc, _ = buildDoc(inst, spec, nil)
	applySecrets(doc, spec.Secrets, nil, "")
	if api := svcOf(doc, "api"); api["entrypoint"] != nil || api["secrets"] == nil {
		t.Fatalf("unwrapped %v", api)
	}
}

func TestArgvFollowsDockersRule(t *testing.T) {
	img := imageConfig{}
	img.Config.Entrypoint, img.Config.Cmd = []string{"/docker-entrypoint.sh"}, []string{"sh", "-c", "echo $HOME"}
	for _, c := range []struct {
		svc  map[string]any
		want []string
	}{
		{map[string]any{}, []string{"/docker-entrypoint.sh", "sh", "-c", "echo $$HOME"}},
		{map[string]any{"command": []any{"serve"}}, []string{"/docker-entrypoint.sh", "serve"}},
		{map[string]any{"entrypoint": []any{"/bin/app"}}, []string{"/bin/app"}}, // its own entrypoint drops the image's cmd
		{map[string]any{"entrypoint": []any{"/bin/app"}, "command": []any{"-v"}}, []string{"/bin/app", "-v"}},
	} {
		got, err := argvOf(c.svc, img)
		if err != nil || !slices.Equal(got, c.want) {
			t.Fatalf("%v: %v %v, want %v", c.svc, got, err, c.want)
		}
	}
	if _, err := argvOf(map[string]any{}, imageConfig{}); err == nil {
		t.Fatal("nothing to run, and no error")
	}
}

func TestEnvExecNeedsAStaticLinuxBuild(t *testing.T) {
	if err := EnvExecSupported("darwin", "/whatever"); err == nil || !strings.Contains(err.Error(), "only a Linux build") {
		t.Fatalf("darwin: %v", err)
	}
	if runtime.GOOS != "linux" {
		t.Skip("builds Linux binaries")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	os.WriteFile(src, []byte("package main\nimport \"net\"\nfunc main() { net.Dial(\"tcp\", \"x\") }\n"), 0o644)
	build := func(name string, cgo string) string {
		out := filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", out, src)
		cmd.Env = append(os.Environ(), "CGO_ENABLED="+cgo, "GOFLAGS=")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("go build: %v %s", err, b)
		}
		return out
	}
	if err := EnvExecSupported("linux", build("static", "0")); err != nil {
		t.Fatalf("static: %v", err)
	}
	if _, err := exec.LookPath("gcc"); err == nil {
		if err := EnvExecSupported("linux", build("dynamic", "1")); err == nil || !strings.Contains(err.Error(), "CGO_ENABLED=0") {
			t.Fatalf("dynamic: %v", err)
		}
	}
	if err := imageSupported(imageConfig{Os: "linux", Architecture: "riscv64"}, "amd64"); err == nil {
		t.Fatal("an image of another arch")
	}
	if err := imageSupported(imageConfig{Os: "linux", Architecture: "amd64"}, "amd64"); err != nil {
		t.Fatal(err)
	}
}

// A container holt's binary cannot run in fails the up before any image is
// built: an app that reads env only must not start without its secrets.
func TestSecretsEnvWhereHoltCannotRunFailsTheUp(t *testing.T) {
	notELF := filepath.Join(t.TempDir(), "holt")
	os.WriteFile(notELF, []byte("#!/bin/sh\n"), 0o755)
	old := selfPath
	selfPath = func() (string, error) { return notELF, nil }
	t.Cleanup(func() { selfPath = old })
	inst, spec := shopSpec(nil)
	spec.Secrets = map[string]driver.Delivery{"api": {Files: map[string]string{"API_KEY": "/state/API_KEY"}, Env: true}}
	doc, err := buildDoc(inst, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = envWraps(context.Background(), inst, doc, spec.Secrets)
	if err == nil || !strings.Contains(err.Error(), "secrets_env for api") || !strings.Contains(err.Error(), "starts nothing") {
		t.Fatalf("got %v", err)
	}
	// Without secrets_env there is nothing to refuse.
	spec.Secrets["api"] = driver.Delivery{Files: spec.Secrets["api"].Files}
	if _, _, err := envWraps(context.Background(), inst, doc, spec.Secrets); err != nil {
		t.Fatal(err)
	}
}

// What keeps running keeps the secrets_env entrypoint of the last file.
func TestLastWraps(t *testing.T) {
	doc := func() map[string]any {
		return map[string]any{"services": map[string]any{"api": map[string]any{"image": "x", "command": []any{"serve"}}, "db": map[string]any{"image": "y"}}}
	}
	deliver := map[string]driver.Delivery{"api": {Files: map[string]string{"KEY": "/s/KEY"}, Env: true}}
	was := doc()
	if err := applySecrets(was, deliver, map[string][]string{"api": {"/entry", "serve"}}, "/bin/holt"); err != nil {
		t.Fatal(err)
	}
	want, _ := yaml.Marshal(was)
	var old lastDoc
	if err := yaml.Unmarshal(want, &old); err != nil {
		t.Fatal(err)
	}
	now := doc()
	wrap, bin := lastWraps(old)
	if err := applySecrets(now, deliver, wrap, bin); err != nil {
		t.Fatal(err)
	}
	if got, _ := yaml.Marshal(now); string(got) != string(want) {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
