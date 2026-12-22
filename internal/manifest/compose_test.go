package manifest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestComposeDefinesFollowsInclude(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("compose.yml", "include:\n  - mail/mail.yml\n  - path: [db.yml]\nservices:\n  app: {image: x}\n")
	write("mail/mail.yml", "include:\n  - path: ../compose.yml\nservices:\n  mailpit: {image: x, profiles: [mail]}\n")
	write("db.yml", "services:\n  db: {image: x}\n")
	got, all := ComposeDefines([]string{filepath.Join(dir, "compose.yml")})
	if want := []string{"app", "db", "mailpit"}; !slices.Equal(got, want) || !all {
		t.Fatalf("got %v %v, want %v", got, all, want)
	}
	// Includes only compose can read: said to be missing, and no error to a
	// project that merely has them.
	for _, in := range []string{"${DIR:-sub}/a.yml", "https://example.com/x.git#main:compose.yml", "oci://example.com/x:1"} {
		write("other.yml", "include: [\""+in+"\"]\nservices:\n  app: {image: x}\n")
		f := []string{filepath.Join(dir, "other.yml")}
		if got, all := ComposeDefines(f); !slices.Equal(got, []string{"app"}) || all {
			t.Errorf("%s: got %v %v", in, got, all)
		}
		if got, err := ComposeServices(f); err != nil || !slices.Equal(got, []string{"app"}) {
			t.Errorf("%s: got %v %v", in, got, err)
		}
	}
}
