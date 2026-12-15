package dataset

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestEncryptStdin(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(plain, []byte("INSERT INTO t VALUES (1);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(plain)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	stdin := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = stdin }()
	key, _, _ := Keygen()
	encrypted := filepath.Join(dir, "out.age")
	if _, err := Encrypt("-", encrypted, []byte(key)); err != nil {
		t.Fatal(err)
	}
	r, err := Open(encrypted, []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, _ := io.ReadAll(r); string(got) != "INSERT INTO t VALUES (1);\n" {
		t.Errorf("decrypted %q", got)
	}
}

func TestCheck(t *testing.T) {
	for _, d := range []Dataset{{SHA256: strings.Repeat("a", 64), Run: "x"}, {URL: "f", Run: "x", SHA256: "abc"}, {URL: "f", SHA256: strings.Repeat("a", 64)}} {
		if d.Check("d") == nil {
			t.Errorf("%+v passed", d)
		}
	}
}

// A server that stops sending is given up after stallAfter, not waited on
// forever; one that keeps sending, however slowly, is not.
func TestFetchGivesUpOnAStalledDownload(t *testing.T) {
	defer func(d time.Duration) { stallAfter = d }(stallAfter)
	stallAfter = 300 * time.Millisecond
	body := []byte(strings.Repeat("x", 10))
	sum := sha256.Sum256(body)
	want := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		for i := range body {
			w.Write(body[i : i+1])
			w.(http.Flusher).Flush()
			if r.URL.Path == "/stalls" && i == 4 {
				<-r.Context().Done() // sends half, then nothing
				return
			}
			time.Sleep(100 * time.Millisecond) // slow, but under stallAfter between bytes
		}
	}))
	defer srv.Close()

	start := time.Now()
	_, err := Fetch(context.Background(), srv.URL+"/stalls", want, t.TempDir())
	if !errors.Is(err, errStalled) || time.Since(start) > 5*time.Second {
		t.Fatalf("stalled download: %v after %s", err, time.Since(start))
	}
	if _, err := Fetch(context.Background(), srv.URL+"/slow", want, t.TempDir()); err != nil {
		t.Fatalf("a slow download that keeps sending: %v", err)
	}
}
