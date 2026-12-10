// Package services finds each developer's own credentials for the service
// registry's environments. It runs only the lookups a registry entry names,
// and reports where a value is, never the value.
package services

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
	Service, Env, Var string
	Bound             string // its binding before this run, if any
	From              string // a source found now; "" for none
	Where             string // where, in words: no value
	Refused           string // why a value found was refused
	Mint              bool   // none found, but the registry mints one
}

// Bindable reports whether the result is a new binding to offer.
func (r Result) Bindable() bool { return r.From != "" && r.Refused == "" && r.From != r.Bound }

// Discover runs the lookups of every credential of the named services (all
// when none), in order, skipping production environments.
func Discover(ctx context.Context, reg map[string]*workspace.Service, names []string, b config.Bindings) ([]Result, error) {
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(reg))
	}
	var out []Result
	for _, sname := range names {
		s, ok := reg[sname]
		if !ok {
			return nil, fmt.Errorf("no service %q in the registry", sname)
		}
		for _, ename := range slices.Sorted(maps.Keys(s.Envs)) {
			e := s.Envs[ename]
			if e.Class == "production" {
				continue
			}
			for _, cname := range slices.Sorted(maps.Keys(e.Credentials)) {
				c := e.Credentials[cname]
				r := Result{Service: sname, Env: ename, Var: cname, Bound: b.Get(sname, ename, cname)}
				for _, l := range c.Find {
					from, where, err := find(ctx, l)
					if err != nil {
						r.Where = err.Error()
						continue
					}
					if from == "" {
						continue
					}
					r.From, r.Where = from, where
					val, err := secrets.Read(ctx, from)
					switch {
					case err != nil:
						r.Refused = "unreadable: " + err.Error()
					case len(val) == 0:
						r.Refused = "empty"
					default:
						if err := (secrets.Value{LooksLike: c.LooksLike}).Check(val); err != nil {
							r.Refused = err.Error()
						}
					}
					clear(val)
					break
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
		return "gcp:" + names[0], fmt.Sprintf("gcp secret %s, labelled %s", names[0], l.GCP.Label), nil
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
