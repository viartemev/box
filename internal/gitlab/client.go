package gitlab

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

// NewClient returns an HTTP client for a corporate GitLab host that resolves
// names through box's own resolver (dnsAddr, host:port) instead of the system
// one: on a Mac whose system DNS does not know the corporate zone, plain Go
// lookups fail with "no such host" while sandboxes resolve the same name fine.
// caFile, if it exists, is added to the system roots (corporate CA).
func NewClient(dnsAddr, caFile string) *http.Client {
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, dnsAddr)
	}}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if pem, err := os.ReadFile(caFile); err == nil {
		roots.AppendCertsFromPEM(pem)
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialContext:     (&net.Dialer{Timeout: 5 * time.Second, Resolver: resolver}).DialContext,
			TLSClientConfig: &tls.Config{RootCAs: roots},
		},
		CheckRedirect: noRedirect,
	}
}

// noRedirect stops at the first redirect. The token travels in PRIVATE-TOKEN,
// and net/http keeps custom headers on a redirect to another host (it strips
// only Authorization, Cookie and WWW-Authenticate): an SSO portal, a captive
// portal or a moved GitLab would get the agent's PAT from Location.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// ErrRedirect: GitLab answered with a redirect, which box never follows with
// a token. It is neither "unreachable" nor "not an agent": the host is wrong.
var ErrRedirect = errors.New("GitLab перенаправляет запрос")

// do sends a request that carries the token. Whatever client the caller gives
// (nil, the default one, a test's), it is used with redirects off, and a 3xx
// answer is an error that names where it pointed.
func do(client *http.Client, req *http.Request) (*http.Response, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	c := *client
	c.CheckRedirect = noRedirect
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		to := "без Location"
		if u, err := req.URL.Parse(resp.Header.Get("Location")); err == nil && u.Host != "" {
			to = u.Host
		}
		return nil, fmt.Errorf("%w: %s на %s, токен туда не отправлен. Проверьте host сервиса (%s) и VPN", ErrRedirect, resp.Status, to, req.URL.Host)
	}
	return resp, nil
}
