package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/mbroadhead/holt/internal/dataset"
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
	var names []string
	for _, n := range slices.Sorted(maps.Keys(p.Workspace.Datasets)) {
		if p.Workspace.Datasets[n].Key == name {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no dataset in %s has key %s", p.Workspace.File, name)
	}
	r := p.Resolver()
	r.For = "dataset rotate " + name
	// Only an age store can take the new key: check before any file is written.
	if _, err := r.Has(name, p.Secrets.Values[name].From); err != nil {
		return nil, fmt.Errorf("secret %s: %w; rotate a key holt does not keep by hand", name, err)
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
		d := p.Workspace.Datasets[n]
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
	return out, r.Set(name, p.Secrets.Values[name].From, []byte(key))
}
