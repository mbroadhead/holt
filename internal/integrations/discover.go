// Package integrations finds each developer's own credentials for the
// environments of integrations. It runs only the lookups an integration names,
// and reports where a value is, never the value.
package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/secrets"
	"github.com/mbroadhead/holt/internal/workspace"
)

// Result is what discovery learned of one credential.
type Result struct {
	Integration, Env, Var string
	Bound                 string // its binding before this run, if any
	From                  string // a source found now; "" for none
	Where                 string // where, in words: no value
	Refused               string // why a value found was refused
	Mint                  bool   // none found, but the integration mints one
	Skipped               bool   // a command lookup was not run
}

// check reads a value found and says why it is refused, "" for none.
func check(ctx context.Context, from, looksLike string) string {
	val, err := secrets.Read(ctx, from)
	defer clear(val)
	switch {
	case err != nil:
		return "unreadable: " + err.Error()
	case len(val) == 0:
		return "empty"
	}
	if err := (secrets.Value{LooksLike: looksLike}).Check(val); err != nil {
		return err.Error()
	}
	return ""
}

// Commands is every command lookup of the named integrations (all when none):
// shell an integration file, perhaps a remote team repo's, would run here.
func Commands(reg map[string]*workspace.Integration, names []string) []string {
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(reg))
	}
	var out []string
	for _, n := range names {
		if s := reg[n]; s != nil {
			for _, e := range s.Envs {
				for _, c := range e.Credentials {
					for _, l := range c.Find {
						if l.Command != "" && e.Class != "production" && !slices.Contains(out, l.Command) {
							out = append(out, l.Command)
						}
					}
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// Bindable reports whether the result is a new binding to offer.
func (r Result) Bindable() bool { return r.From != "" && r.Refused == "" && r.From != r.Bound }

// Discover runs the lookups of every credential of the named integrations (all
// when none), in order, skipping production environments.
// Command lookups run only with commands set, which a person allows.
func Discover(ctx context.Context, reg map[string]*workspace.Integration, names []string, b config.Bindings, commands bool) ([]Result, error) {
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(reg))
	}
	var out []Result
	for _, sname := range names {
		s, ok := reg[sname]
		if !ok {
			return nil, fmt.Errorf("no integration %q", sname)
		}
		for _, ename := range slices.Sorted(maps.Keys(s.Envs)) {
			e := s.Envs[ename]
			if e.Class == "production" {
				continue
			}
			for _, cname := range slices.Sorted(maps.Keys(e.Credentials)) {
				c := e.Credentials[cname]
				r := Result{Integration: sname, Env: ename, Var: cname, Bound: b.Get(sname, ename, cname)}
				for _, l := range c.Find {
					if l.Command != "" && !commands {
						r.Skipped = true // a shell command from an integration file: a person allows it first
						continue
					}
					from, where, err := find(ctx, l)
					if err != nil {
						if r.From == "" {
							r.Where = err.Error()
						}
						continue
					}
					if from == "" {
						continue
					}
					refused := check(ctx, from, c.LooksLike)
					if refused == "" {
						r.From, r.Where, r.Refused = from, where, ""
						break
					}
					if r.From == "" { // keep the first refusal unless a later lookup does better
						r.From, r.Where, r.Refused = from, where, refused
					}
				}
				r.Mint = r.From == "" && c.Mint != ""
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// find runs one lookup: the from: of a value it found, and where in words.
func find(ctx context.Context, l workspace.Lookup) (from, where string, err error) {
	switch {
	case l.OnePassword != nil:
		out, err := run(ctx, "op", "item", "list", "--tags", l.OnePassword.Tag, "--format", "json")
		if err != nil {
			return "", "", err
		}
		var items []struct {
			ID    string `json:"id"`
			Vault struct {
				Name string `json:"name"`
			} `json:"vault"`
		}
		if err := json.Unmarshal(out, &items); err != nil || len(items) == 0 {
			return "", "", err
		}
		out, err = run(ctx, "op", "item", "get", items[0].ID, "--format", "json")
		if err != nil {
			return "", "", err
		}
		var item struct {
			Fields []struct {
				Type      string `json:"type"`
				Reference string `json:"reference"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(out, &item); err != nil {
			return "", "", fmt.Errorf("op item get: %w", err)
		}
		for _, f := range item.Fields {
			if f.Type == "CONCEALED" && f.Reference != "" {
				where = fmt.Sprintf("1password item tagged %s in vault %q", l.OnePassword.Tag, items[0].Vault.Name)
				if len(items) > 1 {
					where += fmt.Sprintf(" (the first of %d)", len(items))
				}
				return "1password:" + f.Reference, where, nil
			}
		}
		return "", "", nil
	case l.GCP != nil:
		args := []string{"secrets", "list", "--filter=labels." + l.GCP.Label, "--format=value(name)"}
		if l.GCP.Project != "" {
			args = append(args, "--project="+l.GCP.Project)
		}
		out, err := run(ctx, "gcloud", args...)
		if err != nil {
			return "", "", err
		}
		names := strings.Fields(string(out))
		if len(names) == 0 {
			return "", "", nil
		}
		name := names[0][strings.LastIndex(names[0], "/")+1:]
		ref := name
		if l.GCP.Project != "" {
			ref = "projects/" + l.GCP.Project + "/secrets/" + name // read from that project, not gcloud's default
		}
		return "gcp:" + ref, fmt.Sprintf("gcp secret %s, labelled %s", ref, l.GCP.Label), nil
	case l.Keychain != nil:
		ref, args := l.Keychain.Service, []string{"find-generic-password", "-s", l.Keychain.Service}
		if l.Keychain.Account != "" {
			ref += "/" + l.Keychain.Account
			args = append(args, "-a", l.Keychain.Account)
		}
		if _, err := run(ctx, "security", args...); err != nil {
			return "", "", nil // not in the keychain
		}
		return "keychain:" + ref, "keychain item " + ref, nil
	default:
		val, err := secrets.Read(ctx, "command:"+l.Command)
		if err != nil || len(bytes.TrimSpace(val)) == 0 {
			return "", "", nil // nothing printed: not configured here
		}
		clear(val)
		return "command:" + l.Command, "output of " + l.Command, nil
	}
}

func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrNotFound) {
		return nil, fmt.Errorf("%s is not installed", name)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
