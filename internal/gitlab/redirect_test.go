package gitlab

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A GitLab that redirects (SSO, a captive portal, a moved host) must not get
// the token forwarded: net/http keeps PRIVATE-TOKEN on a cross-host redirect.
func TestTokenNeverFollowsRedirect(t *testing.T) {
	var leaked atomic.Value
	leaked.Store("")
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(r.Header.Get("PRIVATE-TOKEN"))
		w.Write([]byte(`{"username":"agent-x","expires_at":"2026-12-01","token":"stolen"}`))
	}))
	defer other.Close()
	_, port, _ := net.SplitHostPort(other.Listener.Addr().String())
	gl := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://sso.example.com:"+port+"/login", http.StatusTemporaryRedirect)
	}))
	defer gl.Close()
	// Both test servers share one certificate (example.com among its names).
	client := gl.Client()
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "sso.example.com:") {
			addr = other.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	host := strings.TrimPrefix(gl.URL, "https://")

	_, err := CheckAgent(client, host, "PAT", "")
	if !errors.Is(err, ErrRedirect) || errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "sso.example.com") {
		t.Errorf("CheckAgent: %v", err)
	}
	if _, err := TokenAlive(client, host, "PAT"); !errors.Is(err, ErrRedirect) {
		t.Errorf("TokenAlive: %v", err)
	}
	if _, err := Expiry(client, host, "PAT"); !errors.Is(err, ErrRedirect) {
		t.Errorf("Expiry: %v", err)
	}
	if _, _, err := MergeRights(client, host, "PAT"); !errors.Is(err, ErrRedirect) {
		t.Errorf("MergeRights: %v", err)
	}
	r := &Rotator{Host: host, Client: client, Now: func() time.Time { return time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC) }}
	if _, err := r.rotate("PAT"); !errors.Is(err, ErrRedirect) {
		t.Errorf("rotate: %v", err)
	}
	if v := leaked.Load().(string); v != "" {
		t.Errorf("другой хост получил PRIVATE-TOKEN %q", v)
	}
	// The resolver-aware client refuses redirects on its own, too.
	if NewClient("127.0.0.1:53", "").CheckRedirect == nil {
		t.Error("NewClient следует редиректам")
	}
}
