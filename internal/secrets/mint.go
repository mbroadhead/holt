package secrets

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// mintKey is where a minted value lives in the personal store; a slash
// keeps it apart from values named by env var.
func mintKey(instance, name string) string { return instance + "/" + name }

func (r *Resolver) personal() *AgeStore { return r.store(BackendConfig{Type: "age"}) }

// mint returns the instance's own value of name, running the mint command the
// first time and keeping its output until Revoke.
func (r *Resolver) mint(ctx context.Context, name string, v Value) ([]byte, error) {
	if r.Instance == "" {
		return nil, fmt.Errorf("secret %s is minted per instance: run holt up in a checkout first", name)
	}
	store, key := r.personal(), mintKey(r.Instance, name)
	if e, ok, err := store.Entry(key); err != nil {
		return nil, err
	} else if ok {
		r.audit(name, "mint", "minted copy")
		return e.Value, nil
	}
	out, err := r.shell(ctx, v.Mint, nil)
	if err != nil {
		return nil, fmt.Errorf("secret %s: mint: %w", name, err)
	}
	val := bytes.TrimRight(out, "\r\n")
	if len(val) == 0 {
		return nil, fmt.Errorf("secret %s: mint printed nothing", name)
	}
	// Checked before it is kept: a kept bad value would fail every later up
	// and never be minted again.
	if err := v.Check(val); err != nil {
		err = fmt.Errorf("secret %s: minted: %w", name, err)
		if v.Revoke == "" {
			return nil, err
		}
		if _, rerr := r.shell(ctx, v.Revoke, []string{name + "=" + string(val)}); rerr == nil {
			r.audit(name, "mint", "revoked")
			return nil, err
		}
		// Revoke failed: keep it so holt destroy retries the revoke; resolve still refuses it.
	}
	if err := store.Put(map[string]Entry{key: {Value: val, Source: "mint", Fetched: r.now()}}); err != nil {
		return nil, fmt.Errorf("secret %s: keeping the minted value: %w", name, err)
	}
	r.audit(name, "mint", "minted")
	return val, nil
}

// Revoke runs each minted value's revoke command, with the value in its env
// var, and forgets the value. A failed revoke keeps it, so a rerun retries.
func (r *Resolver) Revoke(ctx context.Context) ([]string, error) {
	minted := false
	for _, v := range r.Config.Values {
		minted = minted || v.Mint != ""
	}
	// shortcut: values minted under a config that no longer mints anything
	// stay in the store; sweep them if that turns up in practice.
	if !minted || r.Instance == "" {
		return nil, nil
	}
	store := r.personal()
	names, err := store.Names()
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var revoked []string
	for _, key := range names {
		name, ok := strings.CutPrefix(key, r.Instance+"/")
		if !ok {
			continue
		}
		if cmd := r.Config.Values[name].Revoke; cmd != "" {
			e, _, _ := store.Entry(key)
			if _, err := r.shell(ctx, cmd, []string{name + "=" + string(e.Value)}); err != nil {
				return revoked, fmt.Errorf("secret %s: revoke: %w; fix it and rerun, or drop revoke to forget the value without revoking", name, err)
			}
			r.audit(name, "mint", "revoked")
			revoked = append(revoked, name)
		}
		if err := store.Delete(key); err != nil {
			return revoked, err
		}
	}
	return revoked, nil
}

// shell runs a mint or revoke command in Dir with the instance's env; its
// stderr goes to holt's, its stdout is returned.
func (r *Resolver) shell(ctx context.Context, command string, extra []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = r.Dir
	cmd.Env = append(append(append(os.Environ(), r.Vars...), "HOLT_INSTANCE="+r.Instance), extra...)
	cmd.Stderr = os.Stderr
	return cmd.Output()
}
