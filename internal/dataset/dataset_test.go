package dataset

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptFetchOpen(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(plain, []byte("INSERT INTO t VALUES (1);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, _, err := Keygen()
	if err != nil {
		t.Fatal(err)
	}
	encrypted := filepath.Join(dir, "dump.sql.age")
	sum, err := Encrypt(plain, encrypted, []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Encrypt(plain, encrypted, []byte(key)); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Errorf("encrypt over an existing file: %v", err)
	}
	if err := (Dataset{URL: encrypted, SHA256: sum, Run: "cat"}).Check("db"); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(encrypted)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; w.Write(data) }))
	defer srv.Close()
	cache := filepath.Join(dir, "cache")
	for range 2 {
		path, err := Fetch(context.Background(), srv.URL+"/dump.sql.age", sum, cache)
		if err != nil {
			t.Fatal(err)
		}
		r, err := Open(path, []byte("# created: now\n"+key+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(got) != "INSERT INTO t VALUES (1);\n" {
			t.Fatalf("got %q, %v", got, err)
		}
	}
	if hits != 1 {
		t.Errorf("downloaded %d times, want once", hits)
	}

	// The wrong hash is refused, and nothing is kept under it.
	wrong := strings.Repeat("0", 64)
	if _, err := Fetch(context.Background(), srv.URL+"/x", wrong, cache); err == nil || !strings.Contains(err.Error(), "not using it") {
		t.Errorf("wrong sum: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache, wrong)); err == nil {
		t.Error("a file that failed its check was kept")
	}
	if _, err := Fetch(context.Background(), plain, sum, cache); err == nil {
		t.Error("a local file with the wrong sum was accepted")
	}

	other, _, _ := Keygen()
	if _, err := Open(encrypted, []byte(other)); err == nil {
		t.Error("another key opened it")
	}
}

func TestCheck(t *testing.T) {
	for _, d := range []Dataset{{SHA256: strings.Repeat("a", 64), Run: "x"}, {URL: "f", Run: "x", SHA256: "abc"}, {URL: "f", SHA256: strings.Repeat("a", 64)}} {
		if d.Check("d") == nil {
			t.Errorf("%+v passed", d)
		}
	}
}
