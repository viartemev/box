package policy

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadCACreatesOnceAndKeepsKeyPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "policy-ca")
	ca, err := LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{
		dir:                              0o700 | os.ModeDir,
		filepath.Join(dir, "ca.pem"):     0o600,
		filepath.Join(dir, "ca-key.pem"): 0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != want {
			t.Errorf("%s: права %v, ожидали %v", path, fi.Mode(), want)
		}
	}
	// A second session must get the same CA: msb of the first trusts that one.
	again, err := LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !again.cert.Equal(ca.cert) || ca.CertFile != filepath.Join(dir, "ca.pem") {
		t.Error("при повторной загрузке CA сменился")
	}
}

func TestLeafIsSignedForHost(t *testing.T) {
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Leaf("gitlab.example.com")
	if err != nil {
		t.Fatal(err)
	}
	opts := x509.VerifyOptions{Roots: ca.Pool(), DNSName: "gitlab.example.com", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if _, err := leaf.Leaf.Verify(opts); err != nil {
		t.Errorf("сертификат не проверяется нашим CA: %v", err)
	}
	opts.DNSName = "other.example.com"
	if _, err := leaf.Leaf.Verify(opts); err == nil {
		t.Error("сертификат подошёл чужому хосту")
	}
	if again, _ := ca.Leaf("gitlab.example.com"); again != leaf {
		t.Error("сертификат хоста должен браться из кеша")
	}
}

// A crash between writing the key and the certificate leaves the key alone:
// no msb ever got that certificate, so the next session makes a new pair.
func TestKeyWithoutCertIsReplaced(t *testing.T) {
	dir := t.TempDir()
	old, err := LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "ca.pem")); err != nil {
		t.Fatal(err)
	}
	ca, err := LoadCA(dir)
	if err != nil {
		t.Fatalf("ключ без сертификата: %v", err)
	}
	if ca.cert.Equal(old.cert) {
		t.Error("ожидали новый CA")
	}
	leaf, err := ca.Leaf("gitlab.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{Roots: ca.Pool(), DNSName: "gitlab.example.com"}); err != nil {
		t.Errorf("новый ключ и сертификат не пара: %v", err)
	}
}

func TestBrokenCAIsAnError(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadCA(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "ca-key.pem")); err != nil {
		t.Fatal(err)
	}
	// Not silently replaced: a running session's msb trusts the old certificate.
	if _, err := LoadCA(dir); err == nil || !strings.Contains(err.Error(), "удалите папку") {
		t.Errorf("CA без ключа: %v", err)
	}
}
