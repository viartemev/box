package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"
)

func caCert(t *testing.T, cn string, ca bool) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  ca,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// The Keychain is searched by substring: only CA certificates of the domain
// itself or a name under it are taken (ca.example.corp, not evilexample.corp).
func TestDomainCAs(t *testing.T) {
	var data []byte
	for _, c := range []struct {
		cn string
		ca bool
	}{
		{"ca.example.corp", true},
		{"intermediate.example.corp", true},
		{"example.corp", true},
		{"gitlab.example.corp", false},
		{"evilexample.corp", true},
		{"example.corp.example.com", true},
	} {
		data = append(data, caCert(t, c.cn, c.ca)...)
	}
	found, names := domainCAs(data, "example.corp")
	var got []string
	for _, n := range names {
		cn, _, _ := strings.Cut(strings.TrimPrefix(n, "CN="), " ")
		got = append(got, cn)
	}
	if want := []string{"ca.example.corp", "intermediate.example.corp", "example.corp"}; !slices.Equal(got, want) {
		t.Errorf("взяты %v, ждали %v", got, want)
	}
	if n := strings.Count(string(found), "BEGIN CERTIFICATE"); n != 3 {
		t.Errorf("в файле %d сертификатов, ждали 3", n)
	}
}
