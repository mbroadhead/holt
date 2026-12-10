package pki

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

func TestLeafVerifiesAgainstItsCA(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, err := CaptureCA(filepath.Join(dir, "ca"), "shop") // any CA will do as the root here
	if err != nil {
		t.Fatal(err)
	}
	ca, key, err := Load(filepath.Join(dir, "ca", "ca.crt"), filepath.Join(dir, "ca", "ca.key"))
	if err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(dir, "certs")
	if made, err := Leaf(ca, key, "api.payments.example", certs); err != nil || !made {
		t.Fatal(made, err)
	}
	leaf, err := readCert(filepath.Join(certs, "api.payments.example.crt"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "api.payments.example", Roots: pool}); err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "other.example", Roots: pool}); err == nil {
		t.Fatal("leaf valid for a name it was not issued for")
	}
	if fi, _ := os.Stat(filepath.Join(certs, "api.payments.example.key")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("leaf key mode %v", fi.Mode())
	}

	// Kept while fresh; reissued when a different CA must sign it.
	before, _ := os.ReadFile(filepath.Join(certs, "api.payments.example.crt"))
	if made, err := Leaf(ca, key, "api.payments.example", certs); err != nil || made {
		t.Fatal(made, err)
	}
	if after, _ := os.ReadFile(filepath.Join(certs, "api.payments.example.crt")); string(after) != string(before) {
		t.Fatal("a fresh leaf was reissued")
	}
	os.RemoveAll(filepath.Join(dir, "ca"))
	if _, _, err := CaptureCA(filepath.Join(dir, "ca"), "shop"); err != nil {
		t.Fatal(err)
	}
	ca2, key2, _ := Load(filepath.Join(dir, "ca", "ca.crt"), filepath.Join(dir, "ca", "ca.key"))
	if _, err := Leaf(ca2, key2, "api.payments.example", certs); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(filepath.Join(certs, "api.payments.example.crt")); string(after) == string(before) {
		t.Fatal("leaf not reissued for a new CA")
	}
}

func TestCaptureCAForMitmproxy(t *testing.T) {
	dir := t.TempDir()
	certPEM, made, err := CaptureCA(dir, "shop")
	if err != nil {
		t.Fatal(err)
	}
	c, err := readCert(filepath.Join(dir, "ca.crt"))
	if err != nil || !made || !c.IsCA || c.Subject.CommonName != "holt capture shop" {
		t.Fatalf("ca %v %v", c, err)
	}
	// mitmproxy's file holds the key, then the same certificate.
	data, _ := os.ReadFile(filepath.Join(dir, "mitmproxy-ca.pem"))
	k, rest := pem.Decode(data)
	if k == nil || k.Type != "PRIVATE KEY" || string(rest) != string(certPEM) {
		t.Fatalf("mitmproxy-ca.pem: %q", data)
	}
	// mitmproxy's leaves name their issuer by the SHA-1 of its key (openssl x509 -ext authorityKeyIdentifier).
	if id, _ := keyID(c.PublicKey); !bytes.Equal(c.SubjectKeyId, id) || len(id) != 20 {
		t.Fatalf("SubjectKeyId %x, want the SHA-1 %x", c.SubjectKeyId, id)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "mitmproxy-ca.pem")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	again, made, _ := CaptureCA(dir, "shop")
	if string(again) != string(certPEM) || made {
		t.Fatal("a fresh CA was regenerated")
	}
}
