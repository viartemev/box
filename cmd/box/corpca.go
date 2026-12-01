package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"box/internal/config"
)

// corpCAPath is where the profile's services expect the corporate CA
// (upstream_ca: ~/.config/box/corp-ca.pem).
func corpCAPath() string { return filepath.Join(config.Dir(), "corp-ca.pem") }

// ensureCorpCA puts the corporate CA in place when a service needs it and it
// is not there yet. In order: the PEM file CORP_CA_FILE; on macOS the CA
// certificates of the company's domain in the Keychain (company.yaml
// corp_ca_domain: example.corp takes CN example.corp and *.example.corp,
// the way a browser-ready Mac has them); else the chain a corporate host
// presents, if this computer trusts it. It reports what it did; an error
// means it could not.
func ensureCorpCA(cfg *config.Config, domain string) (string, error) {
	path := corpCAPath()
	var hosts []string
	for _, n := range slices.Sorted(maps.Keys(cfg.Services)) {
		if s := cfg.Services[n]; s.UpstreamCA == path {
			hosts = append(hosts, s.Host)
		}
	}
	if fi, err := os.Stat(path); len(hosts) == 0 || (err == nil && fi.Size() > 0) {
		return "", nil
	}
	if file := os.Getenv("CORP_CA_FILE"); file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("CORP_CA_FILE: %w", err)
		}
		if !bytes.Contains(data, []byte("BEGIN CERTIFICATE")) {
			return "", fmt.Errorf("CORP_CA_FILE=%s: нет сертификата PEM", file)
		}
		return "CA из " + file, writeFileAtomic(path, data)
	}
	domain = cmp.Or(os.Getenv("CORP_CA_DOMAIN"), domain)
	if runtime.GOOS == "darwin" && domain != "" {
		home, _ := os.UserHomeDir()
		// security -c matches a substring of the name; the domain is checked below.
		out, _ := exec.Command("security", "find-certificate", "-a", "-p", "-c", domain,
			"/Library/Keychains/System.keychain", filepath.Join(home, "Library/Keychains/login.keychain-db")).Output()
		if found, names := domainCAs(out, domain); len(found) > 0 {
			return "CA из Keychain: " + strings.Join(names, ", "), writeFileAtomic(path, found)
		}
	}
	found, err := trustedChain(hosts[0])
	if err != nil {
		where := ""
		if domain != "" {
			where = fmt.Sprintf("в Keychain нет CA домена %s, а ", domain)
		}
		return "", fmt.Errorf("%sцепочку %s этот компьютер не подтвердил (%v).\n"+
			"  Установите корпоративный сертификат, как для браузера, и запустите box setup снова,\n"+
			"  или укажите файл: CORP_CA_FILE=/путь/к/ca.pem box setup", where, hosts[0], err)
	}
	return "CA из цепочки " + hosts[0] + ", которой доверяет этот компьютер", writeFileAtomic(path, found)
}

// domainCAs keeps the CA certificates of the domain out of PEM data: CN is the
// domain itself or a name under it (ca.example.corp, intermediate.example.corp).
func domainCAs(data []byte, domain string) (found []byte, names []string) {
	for rest := data; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return found, names
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA {
			continue
		}
		cn := cert.Subject.CommonName
		if cn != domain && !strings.HasSuffix(cn, "."+domain) {
			continue
		}
		found = append(found, pem.EncodeToMemory(block)...)
		sum := sha256.Sum256(cert.Raw)
		names = append(names, fmt.Sprintf("CN=%s (SHA256 %X)", cn, sum[:8]))
	}
}

// trustedChain returns the CA certificates of the chain host presents, as this
// computer verifies it (on macOS: the Keychain and its trust settings). The
// sandboxes do not see the host's trust store; the file carries it to them.
func trustedChain(host string) ([]byte, error) {
	state, err := hostTLS(host)
	if err != nil {
		return nil, err
	}
	return chainCAs(state)
}

// hostTLS connects to host:443 and verifies its certificate as this computer does.
func hostTLS(host string) (tls.ConnectionState, error) {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", net.JoinHostPort(host, "443"), &tls.Config{ServerName: host})
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer conn.Close()
	return conn.ConnectionState(), nil
}

// chainCAs are the CA certificates of the verified chain, as PEM.
func chainCAs(state tls.ConnectionState) ([]byte, error) {
	var found []byte
	for _, cert := range state.VerifiedChains[0][1:] {
		if cert.IsCA {
			found = append(found, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
		}
	}
	if len(found) == 0 {
		return nil, errors.New("в цепочке нет сертификатов CA")
	}
	return found, nil
}

// privateCA returns the CA certificates of host's chain when the public roots
// do not verify it: a corporate CA that this computer trusts, but msb, which
// checks the real server for the sandbox, does not. nil: a public certificate.
func privateCA(host string) ([]byte, error) {
	state, err := hostTLS(host)
	if err != nil {
		return nil, err
	}
	roots, err := publicRoots()
	if err != nil {
		return nil, err
	}
	inter := x509.NewCertPool()
	for _, c := range state.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	// With Roots set the check is Go's own, without the Keychain.
	if _, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{DNSName: host, Roots: roots, Intermediates: inter}); err == nil {
		return nil, nil
	}
	return chainCAs(state)
}

// publicRoots are the public CAs without those added on this computer: on
// macOS the system bundle (SystemCertPool there also trusts the Keychain's
// corporate CAs), elsewhere the system pool.
func publicRoots() (*x509.CertPool, error) {
	if runtime.GOOS != "darwin" {
		return x509.SystemCertPool()
	}
	const bundle = "/etc/ssl/cert.pem"
	data, err := os.ReadFile(bundle)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, errors.New(bundle + ": нет сертификатов")
	}
	return pool, nil
}
