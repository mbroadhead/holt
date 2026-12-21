package manifest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestComposeServicesFollowsInclude(t *testing.T) {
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
	got, err := ComposeServices([]string{filepath.Join(dir, "compose.yml")})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"app", "db", "mailpit"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
