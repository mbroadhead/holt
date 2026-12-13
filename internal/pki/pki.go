// Package pki makes the certificates intercept and capture need, and the CA
// bundle containers trust them through.
//
// Each instance has two self-signed CAs that only its containers trust,
// never the host: a certificate for a real hostname such as an API's must not
// be one the developer's browsers accept. Intercept's CA signs one leaf per
// intercepted host, on the host machine, and its key never enters a
// container; the leaves' keys do, in the front end that serves them.
// Capture's CA goes into mitmproxy's container, which signs any name with it
// on the fly.
package pki

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const (
	leafLife    = 30 * 24 * time.Hour
	caLife      = 30 * 24 * time.Hour
	renewBefore = 7 * 24 * time.Hour
	// systemImage supplies the public roots every bundle starts from.
	systemImage = "alpine:3.20"
)

// Load reads a CA's PEM certificate and its PEM key (EC, PKCS#1 or PKCS#8).
func Load(certPath, keyPath string) (*x509.Certificate, crypto.Signer, error) {
	cert, err := readCert(certPath)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, err
	}
	b, _ := pem.Decode(data)
	if b == nil {
		return nil, nil, fmt.Errorf("%s: no PEM key", keyPath)
	}
	var key any
	if key, err = x509.ParsePKCS8PrivateKey(b.Bytes); err != nil {
		if key, err = x509.ParseECPrivateKey(b.Bytes); err != nil {
			key, err = x509.ParsePKCS1PrivateKey(b.Bytes)
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", keyPath, err)
	}
	s, ok := key.(crypto.Signer)
	if !ok {
		return nil, nil, fmt.Errorf("%s: not a signing key", keyPath)
	}
	return cert, s, nil
}

func readCert(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b, _ := pem.Decode(data)
	if b == nil {
		return nil, fmt.Errorf("%s: no PEM certificate", path)
	}
	return x509.ParseCertificate(b.Bytes)
}

// Expiry is when the certificate at path stops being valid.
func Expiry(path string) (time.Time, error) {
	c, err := readCert(path)
	if err != nil {
		return time.Time{}, err
	}
	return c.NotAfter, nil
}

// fresh reports whether the certificate at path was signed by ca and has
// more than renewBefore left.
func fresh(path string, ca *x509.Certificate) bool {
	c, err := readCert(path)
	if err != nil || time.Until(c.NotAfter) < renewBefore {
		return false
	}
	return ca == nil || c.CheckSignatureFrom(ca) == nil
}

// Leaf writes dir/<host>.crt and dir/<host>.key, a certificate for host
// signed by ca, unless one from ca with time left is there. made says it
// wrote one: whatever serves the old one must load it.
func Leaf(ca *x509.Certificate, caKey crypto.Signer, host, dir string) (made bool, err error) {
	crt, keyPath := filepath.Join(dir, host+".crt"), filepath.Join(dir, host+".key")
	if fresh(crt, ca) {
		return false, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return false, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(leafLife),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	if err := writeKey(keyPath, key); err != nil {
		return false, err
	}
	return true, os.WriteFile(crt, pemBytes("CERTIFICATE", der), 0o644)
}

// InterceptCA makes sure dir holds intercept's CA for instance, valid for 30
// days: ca.crt and ca.key, which Load reads to sign leaves. It returns the
// certificate's PEM, and whether it made a new CA, which every container
// that read the old one must load.
func InterceptCA(dir, instance string) (certPEM []byte, made bool, err error) {
	return selfSignedCA(dir, "holt intercept "+instance, nil)
}

// CaptureCA makes sure dir holds capture's CA, valid for 30 days: ca.crt,
// ca.key, and mitmproxy-ca.pem (key and certificate), which mitmproxy reads
// from its confdir. It returns the certificate's PEM, and whether it made
// a new CA, which a running mitmproxy must then load.
func CaptureCA(dir, instance string) (certPEM []byte, made bool, err error) {
	return selfSignedCA(dir, "holt capture "+instance, func(key *ecdsa.PrivateKey, certPEM []byte) error {
		// Stale files mitmproxy derived from the old CA would no longer match it.
		for _, f := range []string{"mitmproxy-ca-cert.pem", "mitmproxy-ca-cert.cer", "mitmproxy-ca-cert.p12", "mitmproxy-ca.p12"} {
			os.Remove(filepath.Join(dir, f))
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "mitmproxy-ca.pem"), append(pemBytes("PRIVATE KEY", keyDER), certPEM...), 0o600)
	})
}

// selfSignedCA makes sure dir holds a CA named cn with time left, as ca.crt
// and ca.key; extra writes what else a new one needs before ca.crt, the
// file whose freshness says the rest is there.
func selfSignedCA(dir, cn string, extra func(key *ecdsa.PrivateKey, certPEM []byte) error) (certPEM []byte, made bool, err error) {
	crt := filepath.Join(dir, "ca.crt")
	if fresh(crt, nil) {
		certPEM, err = os.ReadFile(crt)
		return certPEM, false, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, false, err
	}
	skid, err := keyID(&key.PublicKey)
	if err != nil {
		return nil, false, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SubjectKeyId:          skid,
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"holt"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caLife),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, err
	}
	if err := writeKey(filepath.Join(dir, "ca.key"), key); err != nil {
		return nil, false, err
	}
	certPEM = pemBytes("CERTIFICATE", der)
	if extra != nil {
		if err := extra(key, certPEM); err != nil {
			return nil, false, err
		}
	}
	return certPEM, true, os.WriteFile(crt, certPEM, 0o644)
}

// SystemRoots is the public roots of systemImage, cached in cacheDir and
// read again after 30 days.
func SystemRoots(ctx context.Context, cacheDir string) ([]byte, error) {
	path := filepath.Join(cacheDir, "system-roots.pem")
	if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) < 30*24*time.Hour {
		return os.ReadFile(path)
	}
	out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none", "--entrypoint", "cat",
		systemImage, "/etc/ssl/certs/ca-certificates.crt").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(ee.Stderr))
		}
		return nil, fmt.Errorf("reading the public roots from %s: %w", systemImage, err)
	}
	if !bytes.Contains(out, []byte("BEGIN CERTIFICATE")) {
		return nil, fmt.Errorf("reading the public roots from %s: no certificates", systemImage)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, err
	}
	return out, os.WriteFile(path, out, 0o644)
}

// WriteBundle writes the concatenation of parts to path.
func WriteBundle(path string, parts ...[]byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var b bytes.Buffer
	for _, p := range parts {
		b.Write(bytes.TrimSpace(p))
		b.WriteByte('\n')
	}
	return os.WriteFile(path, b.Bytes(), 0o644)
}

func writeKey(path string, key *ecdsa.PrivateKey) error {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	return os.WriteFile(path, pemBytes("EC PRIVATE KEY", der), 0o600)
}

func pemBytes(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

// keyID is RFC 5280's SHA-1 key identifier. Go 1.25 defaults to a truncated
// SHA-256 one, but mitmproxy names its issuer by the SHA-1 one in each leaf,
// and OpenSSL then finds no issuer.
func keyID(pub crypto.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(der, &spki); err != nil {
		return nil, err
	}
	sum := sha1.Sum(spki.PublicKey.Bytes)
	return sum[:], nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}
