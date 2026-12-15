// Package dataset fetches the data an instance starts from, such as a
// client's database dump: downloaded once, checked against its sha256 and,
// when it is encrypted, decrypted with an age key that holt keeps as a secret.
// The large file is encrypted once, to that key; who may read it is who can
// read the secret, so adding a reader rewraps the secret, not the file.
package dataset

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"filippo.io/age"
)

// Dataset is one file piped into run the first time an instance needs it.
type Dataset struct {
	URL     string `yaml:"url"`     // gs://, http(s)://, or a path, relative to the workspace file
	SHA256  string `yaml:"sha256"`  // of the file as stored, encrypted or not
	Key     string `yaml:"key"`     // the secret holding its age key; empty: not encrypted
	In      string `yaml:"in"`      // member whose checkout run runs in; default the anchor
	Service string `yaml:"service"` // run inside this service's container instead
	Run     string `yaml:"run"`     // shell; reads the data, decrypted, on stdin
	// DoneWhen is a shell test in the member's checkout: a dataset already
	// loaded loads again when it fails, as when its files are gone.
	DoneWhen string `yaml:"done_when"`
}

var sumRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Check reports a dataset missing what it needs.
func (d Dataset) Check(name string) error {
	switch {
	case d.URL == "" || d.Run == "":
		return fmt.Errorf("dataset %s: url and run are required", name)
	case !sumRE.MatchString(d.SHA256):
		return fmt.Errorf("dataset %s: sha256 is required, 64 lowercase hex digits: shasum -a 256 <file>", name)
	}
	return nil
}

// Remote reports whether url is downloaded rather than read in place.
func Remote(url string) bool {
	for _, p := range []string{"gs://", "https://", "http://"} {
		if strings.HasPrefix(url, p) {
			return true
		}
	}
	return false
}

// Fetch is a local path holding url, checked against sum: a local file in
// place, else a download kept in cache under its sum, so a new file is a new
// download and the same one is fetched once per machine.
func Fetch(ctx context.Context, url, sum, cache string) (string, error) {
	if !Remote(url) {
		return url, verify(url, sum)
	}
	dst := filepath.Join(cache, sum)
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(cache, sum+".*.part")
	if err != nil {
		return "", err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	fmt.Fprintf(os.Stderr, "holt: downloading %s\n", url)
	if err := download(ctx, url, tmp.Name()); err != nil {
		return "", err
	}
	if err := verify(tmp.Name(), sum); err != nil {
		return "", fmt.Errorf("%s: %w", url, err)
	}
	return dst, os.Rename(tmp.Name(), dst)
}

func download(ctx context.Context, url, dst string) error {
	if strings.HasPrefix(url, "gs://") {
		cmd := exec.CommandContext(ctx, "gcloud", "storage", "cp", url, dst)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("gcloud storage cp %s: %w", url, err)
		}
		return nil
	}
	// A dump may take an hour to download, so no deadline covers the whole
	// file: a connection that sends nothing for stallAfter is given up instead.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	idle := time.AfterFunc(stallAfter, func() { cancel(errStalled) })
	defer idle.Stop()
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", url, stalled(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, progress{resp.Body, idle}); err != nil {
		f.Close()
		return fmt.Errorf("GET %s: %w", url, stalled(ctx, err))
	}
	return f.Close()
}

// stallAfter is how long a download may send nothing before it is given up.
var stallAfter = 2 * time.Minute

var errStalled = errors.New("stalled")

// client is http.DefaultClient's transport with the connection's own steps
// bounded; the body is bounded by stallAfter.
var client = &http.Client{Transport: func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = time.Minute
	return t
}()}

// stalled is err, or why the download was cancelled when it was stallAfter.
func stalled(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errStalled) {
		return fmt.Errorf("nothing received for %s, giving up: %w", stallAfter, errStalled)
	}
	return err
}

// progress resets idle each time a read brings data.
type progress struct {
	r    io.Reader
	idle *time.Timer
}

func (p progress) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.idle.Reset(stallAfter)
	}
	return n, err
}

func verify(path, sum string) error {
	got, err := hashFile(path)
	if err != nil {
		return err
	}
	if got != sum {
		return fmt.Errorf("sha256 is %s, not the %s the config names; not using it", got, sum)
	}
	return nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Open reads path, decrypted with key, an age secret key, unless key is empty.
func Open(path string, key []byte) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil || len(key) == 0 {
		return f, err
	}
	ids, err := age.ParseIdentities(bytes.NewReader(key))
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("the key is not an age secret key: %w", err)
	}
	r, err := age.Decrypt(f, ids...)
	if err != nil {
		f.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{r, f}, nil
}

// Keygen is a new dataset key: an age secret key, and the recipient files
// are encrypted to.
func Keygen() (key, recipient string, err error) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", "", err
	}
	return id.String(), id.Recipient().String(), nil
}

// Encrypt encrypts src into dst, to key's recipient, and returns dst's sha256.
// src "-" is stdin, so a dump piped in is never written in clear.
func Encrypt(src, dst string, key []byte) (string, error) {
	if src == "-" {
		return encrypt(os.Stdin, dst, key)
	}
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	return encrypt(in, dst, key)
}

// Reencrypt writes the file at path, decrypted with oldKey, into dst
// encrypted to newKey, and returns dst's sha256: a key rotation that never
// writes the data in clear.
func Reencrypt(path, dst string, oldKey, newKey []byte) (string, error) {
	in, err := Open(path, oldKey)
	if err != nil {
		return "", err
	}
	defer in.Close()
	return encrypt(in, dst, newKey)
}

func encrypt(in io.Reader, dst string, key []byte) (string, error) {
	ids, err := age.ParseIdentities(bytes.NewReader(key))
	var id *age.X25519Identity
	if err == nil && len(ids) == 1 {
		id, _ = ids[0].(*age.X25519Identity)
	}
	if id == nil {
		return "", errors.Join(errors.New("the key is not one age X25519 secret key"), err)
	}
	if _, err := os.Stat(dst); err == nil {
		return "", fmt.Errorf("%s exists; remove it or name another with -o", dst)
	}
	out, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".*.part")
	if err != nil {
		return "", err
	}
	defer os.Remove(out.Name())
	h := sha256.New()
	w, err := age.Encrypt(io.MultiWriter(out, h), id.Recipient())
	if err == nil {
		_, err = io.Copy(w, in)
	}
	if err == nil {
		err = w.Close()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), os.Rename(out.Name(), dst)
}
