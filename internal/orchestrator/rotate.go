package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/dataset"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/secrets"
	"github.com/mbroadhead/holt/internal/workspace"
)

// Rotated is one dataset a key rotation encrypted again: the new file, the
// url it is to be uploaded to, and its sha256.
type Rotated struct {
	Dataset string `json:"dataset"`
	File    string `json:"file"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
}

// A rotated file's name carries its sha256's first 12 digits; a later
// rotation replaces them rather than adding more.
var rotatedRE = regexp.MustCompile(`\.[0-9a-f]{12}$`)

// RotateKey replaces the dataset key in secret name with a new one, in the
// age store its from: names, so encrypted to that store's current
// recipients, and writes every dataset encrypted to the old key into dir,
// encrypted to the new one. The secret changes only once every file is
// written. The files still have to be uploaded and named in datasets:,
// committed with the store; until then a new instance cannot open the old
// ones. Each instance loads a rotated file again, since its sha256 is new.
func (p Plan) RotateKey(ctx context.Context, name, dir string) ([]Rotated, error) {
	if p.Workspace == nil {
		return nil, errors.New("datasets are in workspace files, and this checkout is in none")
	}
	sets := p.Workspace.Datasets
	if p.Whole != nil {
		sets = p.Whole.Datasets // a component that is off still has its files encrypted to the key
	}
	var names []string
	for _, n := range slices.Sorted(maps.Keys(sets)) {
		if sets[n].Key == name {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no dataset in %s has key %s", p.Workspace.File, name)
	}
	v := p.Secrets.Values[name]
	r := p.Resolver()
	r.For = "dataset rotate " + name
	// Set writes entry name, so only a from: that reads entry name (no ref of
	// its own) and no kept copy elsewhere (which would keep serving the old
	// key) take the new key where it is read.
	if _, ref, _ := strings.Cut(v.From, ":"); ref != "" && ref != name {
		return nil, fmt.Errorf("secret %s reads entry %s of its store, but rotation writes entry %s; rotate it by hand", name, ref, name)
	}
	if v.Keep != "" {
		return nil, fmt.Errorf("secret %s keeps a copy in %s, which would keep serving the old key; rotate it by hand", name, v.Keep)
	}
	// Only an age store holt may write can take the new key: check before any
	// file is written.
	if _, err := r.Has(name, v.From); err != nil {
		return nil, fmt.Errorf("secret %s: %w; rotate a key holt does not keep by hand", name, err)
	}
	store, err := r.StorePath(name, v.From)
	if err != nil {
		return nil, err
	}
	// Another file's datasets may be encrypted to the same entry of the same
	// store; once it holds only the new key, nothing opens them.
	others, err := sharingKey(p.Workspace.File, store, name)
	if err != nil {
		return nil, err
	}
	if len(others) > 0 {
		return nil, fmt.Errorf("datasets in %s use entry %s of %s too, and would be left encrypted to a key no store holds; give them a secret of their own first", strings.Join(others, ", "), name, store)
	}
	if err := secrets.Writable(store); err != nil {
		return nil, fmt.Errorf("secret %s: %w", name, err)
	}
	old, err := r.Value(ctx, name)
	if err != nil {
		return nil, err
	}
	key, _, err := dataset.Keygen()
	if err != nil {
		return nil, err
	}
	var out []Rotated
	for _, n := range names {
		d := sets[n]
		src, err := dataset.Fetch(ctx, d.URL, d.SHA256, downloads())
		if err != nil {
			return nil, fmt.Errorf("dataset %s: %w", n, err)
		}
		stem := rotatedRE.ReplaceAllString(strings.TrimSuffix(path.Base(d.URL), ".age"), "")
		tmp := filepath.Join(dir, stem+".rotating.age")
		sum, err := dataset.Reencrypt(src, tmp, old, []byte(key))
		if err != nil {
			return nil, fmt.Errorf("dataset %s: %w", n, err)
		}
		file := filepath.Join(dir, stem+"."+sum[:12]+".age")
		if err := os.Rename(tmp, file); err != nil {
			return nil, err
		}
		url := file
		if dataset.Remote(d.URL) {
			url = d.URL[:strings.LastIndex(d.URL, "/")+1] + filepath.Base(file)
		}
		out = append(out, Rotated{n, file, url, sum})
	}
	return out, r.Set(name, v.From, []byte(key))
}

// sharingKey names the workspace files other than file whose datasets read
// entry ref of the age store at store. A key a member's holt.yml defines is
// not in its workspace file, so where it reads is unknown: counted as shared.
func sharingKey(file, store, ref string) ([]string, error) {
	all, err := workspace.All()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []string
	for _, ws := range all {
		if ws.File == file {
			continue
		}
		r := &secrets.Resolver{Config: ws.Secrets, Group: ws.Name, StateDir: registry.StateDir(), ConfigDir: config.Dir()}
		for _, d := range ws.Datasets {
			v, ok := ws.Secrets.Values[d.Key]
			if !ok {
				out = append(out, ws.File)
				break
			}
			_, theirs, _ := strings.Cut(v.From, ":")
			if theirs == "" {
				theirs = d.Key
			}
			if path, err := r.StorePath(d.Key, v.From); err == nil && path == store && theirs == ref {
				out = append(out, ws.File)
				break
			}
		}
	}
	return out, nil
}

// RotateNextSteps is what a person must do after RotateKey replaced the key
// in secret name: until the new files are uploaded and named in datasets:,
// an instance that loads one of them (a new one, or one whose done_when
// fails) reads the old file, which the new key cannot open.
func (p Plan) RotateNextSteps(name string, done []Rotated) string {
	from := p.Secrets.Values[name].From
	store := from
	if path, err := p.Resolver().StorePath(name, from); err == nil {
		store = path
	}
	var b strings.Builder
	fmt.Fprintf(&b, "holt: %s now holds a new key, in %s.\n", name, store)
	fmt.Fprintf(&b, "holt: until the steps below are done, no instance on this machine can load these datasets: the files %s names are encrypted to the old key.\n", filepath.Base(p.Workspace.File))
	n := 1
	var uploads []Rotated
	for _, d := range done {
		if dataset.Remote(d.URL) {
			uploads = append(uploads, d)
		}
	}
	if len(uploads) > 0 {
		fmt.Fprintf(&b, "  %d. upload each new file to its url:\n", n)
		for _, d := range uploads {
			if strings.HasPrefix(d.URL, "gs://") {
				fmt.Fprintf(&b, "       gcloud storage cp -n %s %s\n", d.File, d.URL)
			} else {
				fmt.Fprintf(&b, "       %s -> %s\n", d.File, d.URL)
			}
		}
		n++
	}
	fmt.Fprintf(&b, "  %d. in %s, put each dataset's url and sha256 above under datasets:\n", n, p.Workspace.File)
	fmt.Fprintf(&b, "  %d. commit %s and %s together: a teammate who has one without the other cannot load the datasets either\n", n+1, p.Workspace.File, store)
	return b.String()
}
