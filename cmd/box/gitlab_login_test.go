package main

import (
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"box/internal/config"
)

// box login gitlab must not store a personal PAT: rotation would revoke it.
func TestCheckGitLabLogin(t *testing.T) {
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("PRIVATE-TOKEN") {
		case "agent":
			w.Write([]byte(`{"username":"agent-ivanov"}`))
		case "personal":
			w.Write([]byte(`{"username":"ivanov"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))

	ca := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	// Built directly: a config file would not accept a host with a port.
	cfg := &config.Config{DNS: config.DNS{Listen: "127.0.0.1:5353"}, Services: map[string]config.Service{
		"gitlab": {Host: strings.TrimPrefix(srv.URL, "https://"), DNS: "corp", Secret: "gitlab", UpstreamCA: ca, Rotate: "gitlab-pat"},
	}}

	if err := checkGitLabLogin(cfg, "gitlab", "agent"); err != nil {
		t.Errorf("учётка агента: %v", err)
	}
	if err := checkGitLabLogin(cfg, "gitlab", "personal"); err == nil || !strings.Contains(err.Error(), "Не сохраняю") {
		t.Errorf("личный PAT: %v", err)
	}
	if err := checkGitLabLogin(cfg, "gitlab", "revoked"); err == nil {
		t.Error("401: ожидалась ошибка")
	}
	if err := checkGitLabLogin(cfg, "jira", "personal"); err != nil {
		t.Errorf("jira не проверяется: %v", err)
	}
	srv.Close()
	if err := checkGitLabLogin(cfg, "gitlab", "agent"); err != nil {
		t.Errorf("GitLab недоступен — сохранить с предупреждением: %v", err)
	}
}
