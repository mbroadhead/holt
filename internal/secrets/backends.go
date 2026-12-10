package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Version identifies one value of a secret at its source.
type Version struct {
	ID      string    `json:"id,omitempty"`
	Updated time.Time `json:"updated,omitempty"`
}

// Backend is a source of secrets.
type Backend interface {
	Get(ctx context.Context, ref string) ([]byte, Version, error)
	// Latest is the newest version's identity without its value, so a kept
	// copy can be checked cheaply. ErrNoVersion when the source cannot tell.
	Latest(ctx context.Context, ref string) (Version, error)
}

var ErrNoVersion = errors.New("the source does not report versions")

// run runs a backend's CLI. Its stderr goes into the error, never the value.
func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("%s is not installed", name)
		}
		return nil, fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// gcp reads Google Secret Manager with the developer's own gcloud login.
type gcp struct{ project string }

func (g gcp) args(verb, ref string) []string {
	a := []string{"secrets", "versions", verb, "latest", "--secret=" + ref, "--format=json"}
	if g.project != "" {
		a = append(a, "--project="+g.project)
	}
	return a
}

func (g gcp) Get(ctx context.Context, ref string) ([]byte, Version, error) {
	out, err := run(ctx, "gcloud", g.args("access", ref)...)
	if err != nil {
		return nil, Version{}, err
	}
	var r struct {
		Name    string
		Payload struct{ Data string }
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, Version{}, fmt.Errorf("gcloud secrets versions access: %w", err)
	}
	val, err := base64.StdEncoding.DecodeString(r.Payload.Data)
	if err != nil {
		return nil, Version{}, fmt.Errorf("gcloud secrets versions access: %w", err)
	}
	return val, Version{ID: r.Name[strings.LastIndex(r.Name, "/")+1:]}, nil
}

func (g gcp) Latest(ctx context.Context, ref string) (Version, error) {
	out, err := run(ctx, "gcloud", g.args("describe", ref)...)
	if err != nil {
		return Version{}, err
	}
	var r struct {
		Name       string
		CreateTime time.Time
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return Version{}, fmt.Errorf("gcloud secrets versions describe: %w", err)
	}
	return Version{ID: r.Name[strings.LastIndex(r.Name, "/")+1:], Updated: r.CreateTime}, nil
}

// onePassword reads with op, the 1Password CLI. ref is an op:// reference.
type onePassword struct{ account string }

func (o onePassword) args(a ...string) []string {
	if o.account != "" {
		a = append(a, "--account", o.account)
	}
	return a
}

func (o onePassword) Get(ctx context.Context, ref string) ([]byte, Version, error) {
	out, err := run(ctx, "op", o.args("read", "--no-newline", ref)...)
	if err != nil {
		return nil, Version{}, err
	}
	v, _ := o.Latest(ctx, ref) // best effort; a kept copy without a version is re-read when stale
	return out, v, nil
}

// Latest reads the item's version and update time, from op://vault/item/field.
func (o onePassword) Latest(ctx context.Context, ref string) (Version, error) {
	parts := strings.Split(strings.TrimPrefix(ref, "op://"), "/")
	if len(parts) < 3 {
		return Version{}, fmt.Errorf("%q is not op://vault/item/field", ref)
	}
	out, err := run(ctx, "op", o.args("item", "get", parts[1], "--vault", parts[0], "--format", "json")...)
	if err != nil {
		return Version{}, err
	}
	var r struct {
		Version   int       `json:"version"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return Version{}, fmt.Errorf("op item get: %w", err)
	}
	return Version{ID: strconv.Itoa(r.Version), Updated: r.UpdatedAt}, nil
}

// keychain reads the macOS login keychain. ref is service or service/account.
type keychain struct{}

func (keychain) Get(ctx context.Context, ref string) ([]byte, Version, error) {
	service, account, _ := strings.Cut(ref, "/")
	args := []string{"find-generic-password", "-s", service, "-w"}
	if account != "" {
		args = append(args, "-a", account)
	}
	out, err := run(ctx, "security", args...)
	if err != nil {
		return nil, Version{}, err
	}
	return bytes.TrimSuffix(out, []byte("\n")), Version{}, nil
}

func (keychain) Latest(context.Context, string) (Version, error) { return Version{}, ErrNoVersion }

// command runs a shell command, such as a vendor CLI's "print the key", and
// takes its output. Bound from a service registry's find, approved like any source.
type command struct{}

func (command) Get(ctx context.Context, ref string) ([]byte, Version, error) {
	out, err := run(ctx, "sh", "-c", ref)
	if err != nil {
		return nil, Version{}, err
	}
	return bytes.TrimRight(out, "\r\n"), Version{}, nil
}

func (command) Latest(context.Context, string) (Version, error) { return Version{}, ErrNoVersion }

// Read fetches a value from a from: of a builtin backend, outside any
// config: discovery checks a value it found without keeping it.
func Read(ctx context.Context, from string) ([]byte, error) {
	r := &Resolver{}
	bc, ref, err := Config{}.backendOf("VALUE", from)
	if err != nil {
		return nil, err
	}
	val, _, err := r.backend(bc).Get(ctx, ref)
	return val, err
}

// file reads a file, such as a key a developer saved for a tool; ~ is home.
type file struct{}

func expand(ref string) string {
	if strings.HasPrefix(ref, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, ref[2:])
	}
	return ref
}

func (f file) Get(ctx context.Context, ref string) ([]byte, Version, error) {
	b, err := os.ReadFile(expand(ref))
	if err != nil {
		return nil, Version{}, err
	}
	v, _ := f.Latest(ctx, ref)
	return bytes.TrimRight(b, "\r\n"), v, nil
}

func (file) Latest(_ context.Context, ref string) (Version, error) {
	fi, err := os.Stat(expand(ref))
	if err != nil {
		return Version{}, err
	}
	return Version{ID: fi.ModTime().UTC().Format(time.RFC3339Nano), Updated: fi.ModTime()}, nil
}

// pluginBackend runs holt-secret-<type>: one JSON request on stdin
// ({"op":"get"|"latest","ref":...,"backend":{...}}), one JSON reply on stdout
// ({"value":"<base64>","version":{...}} or {"error":"..."}).
type pluginBackend struct{ cfg BackendConfig }

func (p pluginBackend) call(ctx context.Context, op, ref string) ([]byte, Version, error) {
	req, _ := json.Marshal(map[string]any{"op": op, "ref": ref, "backend": p.cfg})
	name := "holt-secret-" + p.cfg.Type
	cmd := exec.CommandContext(ctx, name)
	cmd.Stdin = bytes.NewReader(req)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrNotFound) {
		return nil, Version{}, fmt.Errorf("no backend type %q: neither built in nor %s on PATH", p.cfg.Type, name)
	}
	if err != nil {
		return nil, Version{}, fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	var r struct {
		Value   []byte // base64 in JSON
		Version Version
		Error   string
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, Version{}, fmt.Errorf("%s: reply is not JSON: %w", name, err)
	}
	if r.Error == "no_version" {
		return nil, Version{}, ErrNoVersion
	}
	if r.Error != "" {
		return nil, Version{}, fmt.Errorf("%s: %s", name, r.Error)
	}
	return r.Value, r.Version, nil
}

func (p pluginBackend) Get(ctx context.Context, ref string) ([]byte, Version, error) {
	return p.call(ctx, "get", ref)
}

func (p pluginBackend) Latest(ctx context.Context, ref string) (Version, error) {
	_, v, err := p.call(ctx, "latest", ref)
	return v, err
}

// storeBackend serves an age store as a source.
type storeBackend struct{ s *AgeStore }

func (b storeBackend) Get(_ context.Context, ref string) ([]byte, Version, error) {
	e, ok, err := b.s.Entry(ref)
	if err != nil {
		return nil, Version{}, err
	}
	if !ok {
		return nil, Version{}, fmt.Errorf("%s has no %s; holt secret set or holt secret import puts it there", b.s.Path, ref)
	}
	return e.Value, e.Version, nil
}

func (b storeBackend) Latest(ctx context.Context, ref string) (Version, error) {
	_, v, err := b.Get(ctx, ref)
	return v, err
}
