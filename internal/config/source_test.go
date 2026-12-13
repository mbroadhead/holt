package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// teamRepo is a repo whose branches a/b and a_b hold different files.
func teamRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "team")
	os.MkdirAll(repo, 0o755)
	gitIn(t, repo, "init", "-q", "-b", "main")
	for _, branch := range []string{"a/b", "a_b"} {
		gitIn(t, repo, "checkout", "-q", "--orphan", branch)
		os.WriteFile(filepath.Join(repo, "which"), []byte(branch), 0o644)
		gitIn(t, repo, "add", ".")
		gitIn(t, repo, "commit", "-qm", branch)
	}
	return repo
}

// Refs a/b and a_b name one clone folder: the second is refused, by pull
// and by holt up's read, rather than read as the first.
func TestRefsSharingACloneAreRefused(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	repo := teamRepo(t)
	slash, under := Source{Git: repo, Ref: "a/b"}, Source{Git: repo, Ref: "a_b"}
	if slash.Dir() != under.Dir() {
		t.Skip("the refs no longer share a folder")
	}
	if _, _, err := slash.Pull(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := slash.Fetched(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := under.Fetched(); err == nil || !strings.Contains(err.Error(), "holds a/b") {
		t.Fatalf("a_b read a/b's clone: %v", err)
	}
	if _, _, err := under.Pull(); err == nil || !strings.Contains(err.Error(), "holds a/b") {
		t.Fatalf("a_b pulled over a/b's clone: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(slash.Dir(), "which")); string(data) != "a/b" {
		t.Fatalf("the clone holds %q", data)
	}

	// A clone pulled before markers held the ref is read, and pulled, as before.
	os.WriteFile(slash.pulled(), nil, 0o600)
	if _, _, err := under.Fetched(); err != nil {
		t.Fatalf("an empty marker: %v", err)
	}
	if _, _, err := slash.Pull(); err != nil {
		t.Fatal(err)
	}
}

// A repo the config now names by another URL is fetched from that URL.
func TestPullFollowsANewURL(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	repo := teamRepo(t)
	old := Source{Git: repo, Ref: "a/b"}
	if _, _, err := old.Pull(); err != nil {
		t.Fatal(err)
	}
	// The same repo by another path: here a symlink, as ssh is for https.
	link := filepath.Join(t.TempDir(), "team")
	os.Symlink(repo, link)
	moved := Source{Git: link, Ref: "a/b"}
	os.MkdirAll(filepath.Dir(moved.Dir()), 0o755)
	if err := os.Rename(old.Dir(), moved.Dir()); err != nil { // stand in for a URL Dir maps to the same folder
		t.Fatal(err)
	}
	if _, _, err := moved.Pull(); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, moved.Dir(), "remote", "get-url", "origin"); got != link {
		t.Fatalf("origin is %s, not %s", got, link)
	}
}
