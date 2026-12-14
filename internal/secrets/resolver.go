package secrets

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"filippo.io/age"

	"github.com/mbroadhead/holt/internal/config"
)

// Resolver resolves one workspace's or project's secrets.
type Resolver struct {
	Config    Config
	Group     string // the workspace or project; names the personal store
	StateDir  string // personal stores live in its secrets folder
	ConfigDir string // where holt's own age key file is
	Now       func() time.Time
	Warn      func(format string, args ...any)
	Instance  string   // for the audit log, and the owner of minted values
	For       string   // what asked: exec <cmd>, run <process>, a hook's name
	Dir       string   // where mint and revoke commands run
	Vars      []string // KEY=VALUE added to their env: the instance's

	stores map[string]*AgeStore // by file path, so one decryption serves every backend on it
	keys   *Keys
}

// Keys loads the user's age identities once per resolver.
func (r *Resolver) Keys() (Keys, error) {
	if r.keys == nil {
		k, err := LoadKeys(r.ConfigDir)
		if err != nil {
			return k, err
		}
		r.keys = &k
	}
	return *r.keys, nil
}

func (r *Resolver) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Resolver) warn(format string, args ...any) {
	if r.Warn != nil {
		r.Warn(format, args...)
		return
	}
	fmt.Fprintf(os.Stderr, "holt: "+format+"\n", args...)
}

// PersonalPath is the personal age store of a group, encrypted to the user's own key.
func PersonalPath(stateDir, group string) string {
	return filepath.Join(stateDir, "secrets", group+".age")
}

func (r *Resolver) store(b BackendConfig) *AgeStore {
	path, team := b.File, b.File != ""
	if !team {
		path = PersonalPath(r.StateDir, r.Group)
	}
	if s := r.stores[path]; s != nil {
		return s
	}
	ids := func() ([]age.Identity, error) {
		k, err := r.Keys()
		return k.Identities, err
	}
	recipients := func() ([]age.Recipient, error) {
		list := r.Config.recipientsOf(b)
		if !team {
			k, err := r.Keys()
			if err != nil {
				return nil, err
			}
			if len(k.Own) == 0 {
				return nil, fmt.Errorf("no age key of your own to encrypt %s to; holt secret keygen makes one", path)
			}
			list = k.Own
		}
		var rs []age.Recipient
		for _, s := range list {
			rc, err := ParseRecipient(s)
			if err != nil {
				return nil, fmt.Errorf("recipient %q: %w", short(s), err)
			}
			rs = append(rs, rc)
		}
		return rs, nil
	}
	s := &AgeStore{Path: path, Recipients: recipients, Identities: ids}
	if r.stores == nil {
		r.stores = map[string]*AgeStore{}
	}
	r.stores[path] = s
	return s
}

func (r *Resolver) backend(b BackendConfig) Backend {
	switch b.Type {
	case "age":
		return storeBackend{r.store(b)}
	case "gcp":
		return gcp{b.Project}
	case "1password":
		return onePassword{b.Account}
	case "keychain":
		return keychain{}
	case "file":
		return file{}
	case "command":
		return command{}
	}
	return pluginBackend{b}
}

// keepOf is the age store a value keeps its copy in, or nil.
func (r *Resolver) keepOf(name string, v Value) (*AgeStore, error) {
	if v.Keep == "" {
		return nil, nil
	}
	b, _, err := r.Config.backendOf(name, v.Keep)
	if err != nil {
		return nil, err
	}
	keep := r.store(b)
	if src, _, _ := r.Config.backendOf(name, v.From); src.Type == "age" && r.store(src) == keep {
		return nil, nil // kept where it comes from
	}
	if err := Writable(keep.Path); err != nil {
		// A cache, not the value: fetch on every use rather than fail.
		r.warn("secret %s: not keeping a copy in %s: it is in holt's clone of a workspace source; fetching it on every use", name, v.Keep)
		return nil, nil
	}
	return keep, nil
}

// Env resolves every value, by name.
func (r *Resolver) Env(ctx context.Context) (map[string]string, error) {
	if err := r.Config.Check(); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, name := range r.names() {
		val, err := r.resolve(ctx, name, false)
		if err != nil {
			return nil, err
		}
		out[name] = string(val)
	}
	return out, nil
}

// Value resolves one secret, as Env resolves them all.
func (r *Resolver) Value(ctx context.Context, name string) ([]byte, error) {
	if err := r.Config.Check(); err != nil {
		return nil, err
	}
	if _, ok := r.Config.Values[name]; !ok {
		return nil, fmt.Errorf("no secret %s in secrets.values", name)
	}
	return r.resolve(ctx, name, false)
}

// Has reports whether the age store to already holds name.
func (r *Resolver) Has(name, to string) (bool, error) {
	store, err := r.ageBackend(name, to)
	if err != nil {
		return false, err
	}
	_, ok, err := store.Entry(name)
	return ok, err
}

func (r *Resolver) names() []string {
	var names []string
	for n := range r.Config.Values {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// resolve takes the first that works: a literal; a kept copy younger than
// max_age, or older but still the source's latest version; the source,
// whose value is then kept; a stale copy when the source is unreachable.
func (r *Resolver) resolve(ctx context.Context, name string, force bool) ([]byte, error) {
	val, err := r.fetch(ctx, name, force)
	if err == nil {
		err = r.Config.Values[name].Check(val)
		if err != nil {
			err = fmt.Errorf("secret %s: %w", name, err)
		}
	}
	return val, err
}

func (r *Resolver) fetch(ctx context.Context, name string, force bool) ([]byte, error) {
	v := r.Config.Values[name]
	if v.Value != "" {
		r.audit(name, "holt.local.yml", "literal")
		return []byte(v.Value), nil
	}
	if v.Mint != "" {
		return r.mint(ctx, name, v)
	}
	bc, ref, err := r.Config.backendOf(name, v.From)
	if err != nil {
		return nil, err
	}
	src := r.backend(bc)
	keep, err := r.keepOf(name, v)
	if err != nil {
		return nil, err
	}
	var have Entry
	var ok bool
	if keep != nil {
		if have, ok, err = keep.Entry(name); err != nil {
			return nil, err
		}
	}
	if ok && !force {
		maxAge, _ := config.Duration(v.MaxAge)
		if v.MaxAge == "" || r.now().Sub(have.Fetched) < maxAge {
			r.audit(name, v.From, "store")
			return have.Value, nil
		}
		if lv, err := src.Latest(ctx, ref); err == nil && lv.ID != "" && lv.ID == have.Version.ID {
			have.Fetched = r.now()
			if err := keep.Put(map[string]Entry{name: have}); err != nil {
				r.warn("secret %s: %v", name, err)
			}
			r.audit(name, v.From, "store (checked)")
			return have.Value, nil
		}
	}
	val, ver, err := src.Get(ctx, ref)
	if err != nil {
		if ok && !force { // a pull asked for the source, so its failure is the answer
			r.warn("secret %s: %s unreachable (%v); using the copy fetched %s", name, v.From, err, have.Fetched.Format("2006-01-02 15:04"))
			r.audit(name, v.From, "stale copy")
			return have.Value, nil
		}
		return nil, fmt.Errorf("secret %s from %s: %w", name, v.From, err)
	}
	// Checked before it is kept: a refused value must not replace a good copy.
	if err := v.Check(val); err != nil {
		return nil, fmt.Errorf("secret %s from %s: %w", name, v.From, err)
	}
	if keep != nil {
		if err := keep.Put(map[string]Entry{name: {Value: val, Source: bc.Type + ":" + ref, Version: ver, Fetched: r.now()}}); err != nil {
			return nil, fmt.Errorf("secret %s: keeping it: %w", name, err)
		}
	}
	r.audit(name, v.From, "source")
	return val, nil
}

// Pull fetches the named values, or all, from their sources into their stores now.
func (r *Resolver) Pull(ctx context.Context, names []string) ([]string, error) {
	if err := r.Config.Check(); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		names = r.names()
	}
	var pulled []string
	for _, n := range names {
		v, ok := r.Config.Values[n]
		if !ok {
			return pulled, fmt.Errorf("no secret %s in secrets.values", n)
		}
		if v.Value != "" || v.Keep == "" || v.Mint != "" {
			continue // nothing kept, so nothing to pull
		}
		if keep, err := r.keepOf(n, v); err != nil || keep == nil {
			if err != nil {
				return pulled, err
			}
			continue
		}
		if _, err := r.resolve(ctx, n, true); err != nil {
			return pulled, err
		}
		pulled = append(pulled, n)
	}
	return pulled, nil
}

// Import copies a value from a source into an age store, with its provenance.
func (r *Resolver) Import(ctx context.Context, name, from, to string) error {
	bc, ref, err := r.Config.backendOf(name, from)
	if err != nil {
		return err
	}
	store, err := r.ageBackend(name, to)
	if err != nil {
		return err
	}
	val, ver, err := r.backend(bc).Get(ctx, ref)
	if err != nil {
		return fmt.Errorf("secret %s from %s: %w", name, from, err)
	}
	r.audit(name, from, "import into "+to)
	return store.Put(map[string]Entry{name: {Value: val, Source: bc.Type + ":" + ref, Version: ver, Fetched: r.now()}})
}

// Set puts a typed-in value into an age store.
func (r *Resolver) Set(name, to string, value []byte) error {
	if !envRE.MatchString(name) {
		return fmt.Errorf("secret %q: the name is an env var name", name)
	}
	store, err := r.ageBackend(name, to)
	if err != nil {
		return err
	}
	now := r.now()
	r.audit(name, "", "set into "+to)
	return store.Put(map[string]Entry{name: {Value: value, Source: "set", Version: Version{ID: now.UTC().Format(time.RFC3339Nano), Updated: now}, Fetched: now}})
}

// Rekey re-encrypts an age store to its current recipients.
func (r *Resolver) Rekey(to string) (string, error) {
	store, err := r.ageBackend("", to)
	if err != nil {
		return "", err
	}
	return store.Path, store.Rekey()
}

// StorePath is the file of the age store to names, as Set writes it.
func (r *Resolver) StorePath(name, to string) (string, error) {
	store, err := r.ageBackend(name, to)
	if err != nil {
		return "", err
	}
	return store.Path, nil
}

func (r *Resolver) ageBackend(name, spec string) (*AgeStore, error) {
	b, _, err := r.Config.backendOf(name, spec)
	if err != nil {
		return nil, err
	}
	if b.Type != "age" {
		return nil, fmt.Errorf("%s is a %s backend; only age backends hold values holt writes", spec, b.Type)
	}
	if b.File != "" && len(r.Config.recipientsOf(b)) == 0 {
		return nil, fmt.Errorf("%s is a team file, but secrets.recipients is empty", spec)
	}
	return r.store(b), nil
}

// Status is what holt secret ls shows of one value: never the value.
type Status struct {
	Name    string    `json:"name"`
	From    string    `json:"from"`
	Keep    string    `json:"keep,omitempty"`
	State   string    `json:"state"` // literal, on use, missing, fresh, stale, in store
	Source  string    `json:"source,omitempty"`
	Version string    `json:"version,omitempty"`
	Fetched time.Time `json:"fetched,omitzero"`
}

// List reports every value's state. It decrypts stores but reaches no source.
func (r *Resolver) List() ([]Status, error) {
	if err := r.Config.Check(); err != nil {
		return nil, err
	}
	var out []Status
	for _, n := range r.names() {
		v := r.Config.Values[n]
		st := Status{Name: n, From: v.From, Keep: v.Keep}
		bc, _, _ := r.Config.backendOf(n, v.From)
		keep, err := r.keepOf(n, v)
		if err != nil {
			return nil, err
		}
		var e Entry
		var ok bool
		switch {
		case v.Value != "":
			st.State, st.From = "literal", "holt.local.yml"
		case v.Mint != "":
			st.From, st.State = "mint", "not minted"
			if r.Instance != "" {
				if e, ok, err = r.personal().Entry(mintKey(r.Instance, n)); err != nil {
					return nil, err
				}
				if ok {
					st.State = "minted"
				}
			}
		case keep != nil:
			if e, ok, err = keep.Entry(n); err != nil {
				return nil, err
			}
			st.State = "missing"
			if ok {
				st.State = "fresh"
				if maxAge, _ := config.Duration(v.MaxAge); v.MaxAge != "" && r.now().Sub(e.Fetched) >= maxAge {
					st.State = "stale"
				}
			}
		case bc.Type == "age":
			if e, ok, err = r.store(bc).Entry(n); err != nil {
				return nil, err
			}
			st.State = "missing"
			if ok {
				st.State = "in store"
			}
		default:
			st.State = "on use"
		}
		if ok {
			st.Source, st.Version, st.Fetched = e.Source, e.Version.ID, e.Fetched
		}
		out = append(out, st)
	}
	return out, nil
}
