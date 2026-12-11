package secrets

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"filippo.io/age"
	"filippo.io/age/agessh"
	"filippo.io/age/armor"
	"filippo.io/age/plugin"
	"filippo.io/age/tag"

	"github.com/mbroadhead/holt/internal/config"
)

// ui shows a plugin's messages and prompts, such as a hardware key's PIN, on stderr.
var ui = plugin.NewTerminalUI(func(f string, a ...any) { fmt.Fprintf(os.Stderr, "holt: "+f+"\n", a...) },
	func(f string, a ...any) { fmt.Fprintf(os.Stderr, "holt: warning: "+f+"\n", a...) })

// KeyFile is holt's own age key file, ~/.config/holt/age.txt.
func KeyFile(configDir string) string { return filepath.Join(configDir, "age.txt") }

// Keys is the user's age identities, found the way mise finds its own, so one
// key serves both: $HOLT_AGE_KEY, holt's key file, $MISE_AGE_KEY,
// ~/.config/mise/age.txt, then ~/.ssh/id_ed25519. Own is the public key of
// the first that has one; personal stores are encrypted to it.
type Keys struct {
	Identities []age.Identity
	Own        []string // recipient strings
	From       string   // where the first key came from
}

// LoadKeys finds the user's identities.
func LoadKeys(configDir string) (Keys, error) {
	home, _ := os.UserHomeDir()
	var k Keys
	add := func(where string, text []byte) error {
		ids, own, err := parseKeyFile(text)
		if err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if len(ids) == 0 {
			return nil
		}
		k.Identities = append(k.Identities, ids...)
		// A key with no public-key line must not hide a later one's.
		if k.From == "" || len(k.Own) == 0 && len(own) > 0 {
			k.From, k.Own = where, own
		}
		return nil
	}
	for _, src := range []struct{ where, env, file string }{
		{"$HOLT_AGE_KEY", "HOLT_AGE_KEY", ""},
		{KeyFile(configDir), "", KeyFile(configDir)},
		{"$MISE_AGE_KEY", "MISE_AGE_KEY", ""},
		{"~/.config/mise/age.txt", "", filepath.Join(home, ".config", "mise", "age.txt")},
	} {
		var text []byte
		if src.env != "" {
			text = []byte(os.Getenv(src.env))
		} else if b, err := os.ReadFile(src.file); err == nil {
			text = b
		}
		if len(bytes.TrimSpace(text)) == 0 {
			continue
		}
		if err := add(src.where, text); err != nil {
			return k, err
		}
	}
	// An ssh key works only without a passphrase: holt never prompts for one.
	if pem, err := os.ReadFile(filepath.Join(home, ".ssh", "id_ed25519")); err == nil {
		if id, err := agessh.ParseIdentity(pem); err == nil {
			k.Identities = append(k.Identities, id)
			if len(k.Own) == 0 {
				if pub, err := os.ReadFile(filepath.Join(home, ".ssh", "id_ed25519.pub")); err == nil {
					k.From, k.Own = "~/.ssh/id_ed25519", []string{strings.TrimSpace(string(pub))}
				}
			}
		}
	}
	return k, nil
}

// parseKeyFile reads age's identity file format: native keys, plugin keys,
// and "# public key:" or "# recipient:" comments naming the matching recipient.
func parseKeyFile(text []byte) ([]age.Identity, []string, error) {
	var ids []age.Identity
	var own []string
	var native bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#"):
			for _, p := range []string{"# public key:", "# recipient:"} {
				if r, ok := strings.CutPrefix(line, p); ok {
					own = append(own, strings.TrimSpace(r))
				}
			}
		case strings.HasPrefix(line, "AGE-PLUGIN-"):
			id, err := plugin.NewIdentity(line, ui)
			if err != nil {
				return nil, nil, err
			}
			ids = append(ids, id)
		case line != "":
			native.WriteString(line + "\n")
		}
	}
	if native.Len() > 0 {
		parsed, err := age.ParseIdentities(&native)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range parsed {
			ids = append(ids, id)
			if len(own) == 0 {
				switch id := id.(type) {
				case *age.X25519Identity:
					own = append(own, id.Recipient().String())
				case *age.HybridIdentity:
					own = append(own, id.Recipient().String())
				}
			}
		}
	}
	return ids, own, nil
}

// ParseRecipient reads any recipient age knows: native, post-quantum,
// tagged hardware keys, ssh keys, and plugin recipients.
func ParseRecipient(s string) (age.Recipient, error) {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(s, "ssh-"):
		return agessh.ParseRecipient(s)
	case strings.HasPrefix(s, "age1tag"):
		return tag.ParseRecipient(s)
	}
	if rs, err := age.ParseRecipients(strings.NewReader(s)); err == nil && len(rs) == 1 {
		return rs[0], nil
	}
	return plugin.NewRecipient(s, ui)
}

// Keygen writes a new key to file unless the user already has one, and
// returns the public key to share and where its key lives.
func Keygen(configDir string) (recipient, where string, created bool, err error) {
	k, err := LoadKeys(configDir)
	if err != nil {
		return "", "", false, err
	}
	if len(k.Own) > 0 {
		return k.Own[0], k.From, false, nil
	}
	if len(k.Identities) > 0 {
		return "", k.From, false, fmt.Errorf("%s holds a key but no \"# public key:\" line; add the one it pairs with", k.From)
	}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", "", false, err
	}
	file := KeyFile(configDir)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", "", false, err
	}
	body := fmt.Sprintf("# created: %s\n# public key: %s\n%s\n", time.Now().Format(time.RFC3339), id.Recipient(), id)
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "", false, err
	}
	defer f.Close()
	if _, err := f.WriteString(body); err != nil {
		return "", "", false, err
	}
	return id.Recipient().String(), file, true, nil
}

// Entry is one secret in an age store, with where it came from.
type Entry struct {
	Value   []byte    `json:"value"`
	Source  string    `json:"source,omitempty"` // backend:ref it was fetched from; "set" when typed in
	Version Version   `json:"version"`
	Fetched time.Time `json:"fetched"`
}

// AgeStore is one age file of entries. It is decrypted at most once per
// process unless another process changed it, so a key that prompts (a
// Secure Enclave key) prompts once.
type AgeStore struct {
	Path       string
	Recipients func() ([]age.Recipient, error)
	Identities func() ([]age.Identity, error)

	entries map[string]Entry
	stamp   string // size and mtime of what was decrypted
}

func stampOf(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprint(fi.Size(), fi.ModTime().UnixNano())
}

func (s *AgeStore) load() error {
	if s.entries != nil && s.stamp == stampOf(s.Path) {
		return nil
	}
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		s.entries, s.stamp = map[string]Entry{}, ""
		return nil
	}
	if err != nil {
		return err
	}
	ids, err := s.Identities()
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return fmt.Errorf("%s: no age key to decrypt it; holt secret keygen makes one", s.Path)
	}
	r, err := age.Decrypt(armor.NewReader(bytes.NewReader(data)), ids...)
	if err != nil {
		return fmt.Errorf("%s: %w", s.Path, err)
	}
	plain, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("%s: %w", s.Path, err)
	}
	entries := map[string]Entry{}
	if err := json.Unmarshal(plain, &entries); err != nil {
		return fmt.Errorf("%s: %w", s.Path, err)
	}
	s.entries, s.stamp = entries, stampOf(s.Path)
	return nil
}

// Entry returns the named entry, if the store has it.
func (s *AgeStore) Entry(name string) (Entry, bool, error) {
	if err := s.load(); err != nil {
		return Entry{}, false, err
	}
	e, ok := s.entries[name]
	return e, ok, nil
}

// Names lists the store's entries.
func (s *AgeStore) Names() ([]string, error) {
	if err := s.load(); err != nil {
		return nil, err
	}
	var names []string
	for n := range s.entries {
		names = append(names, n)
	}
	return names, nil
}

// Put sets entries and rewrites the file, encrypted to the store's current
// recipients, under a lock so parallel sessions never drop each other's writes.
func (s *AgeStore) Put(set map[string]Entry) error {
	return s.locked(func() {
		for k, v := range set {
			s.entries[k] = v
		}
	})
}

// Writable refuses a store file inside holt's clone of a remote workspace
// source: holt never writes there (a dirty clone is refused by holt up), and
// a change to a team's store reaches the team only as a commit to its repo.
func Writable(path string) error {
	rel, err := filepath.Rel(config.SourcesDir(), path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	return fmt.Errorf("%s is in holt's clone of a workspace source, which holt never writes to: "+
		"make the change in your own checkout of that repo (name it under workspace_dirs, where a local folder's files win), "+
		"commit and push it, then run holt ws pull", path)
}

// locked applies change to the freshly loaded entries and rewrites the file.
func (s *AgeStore) locked(change func()) error {
	if err := Writable(s.Path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if err := s.load(); err != nil { // re-decrypts only if another process wrote meanwhile
		return err
	}
	change()
	return s.write()
}

func (s *AgeStore) write() error {
	rs, err := s.Recipients()
	if err != nil {
		return err
	}
	if len(rs) == 0 {
		return fmt.Errorf("%s: no recipients to encrypt to", s.Path)
	}
	plain, err := json.Marshal(s.entries)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	aw := armor.NewWriter(&buf)
	w, err := age.Encrypt(aw, rs...)
	if err != nil {
		return fmt.Errorf("%s: %w", s.Path, err)
	}
	if _, err := w.Write(plain); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := aw.Close(); err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.Path); err != nil {
		return err
	}
	s.stamp = stampOf(s.Path)
	return nil
}

// Delete removes entries, under the same lock as Put.
func (s *AgeStore) Delete(names ...string) error {
	return s.locked(func() {
		for _, n := range names {
			delete(s.entries, n)
		}
	})
}

// Rekey re-encrypts the store to its current recipients.
func (s *AgeStore) Rekey() error { return s.Put(nil) }
