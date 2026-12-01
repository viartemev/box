package main

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"box/internal/config"
)

func TestUpstreamCAs(t *testing.T) {
	cfg := &config.Config{Services: map[string]config.Service{
		"gitlab": {Host: "gitlab.corp", UpstreamCA: "/ca.pem"},
		"nexus":  {Host: "nexus.corp", UpstreamCA: "/ca.pem"},
		"jira":   {Host: "jira.corp", UpstreamCA: "/jira.pem"},
		"llm":    {Host: "api.example.com"},
	}}
	want := []caUse{{"/ca.pem", []string{"gitlab.corp", "nexus.corp"}}, {"/jira.pem", []string{"jira.corp"}}}
	for range 20 { // the order must not depend on the caller's
		if got := upstreamCAs(cfg, []string{"nexus", "llm", "jira", "gitlab"}); !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if got := upstreamCAs(cfg, []string{"llm"}); got != nil {
		t.Errorf("сессия без корпоративных сервисов: %v", got)
	}
}

func TestCheckCAFile(t *testing.T) {
	dir := t.TempDir()
	cert := testCert(t)
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")})
	for name, tc := range map[string]struct {
		data []byte
		ok   bool
	}{
		"empty":       {nil, false},
		"garbage":     {[]byte("not a certificate"), false},
		"key only":    {key, false},
		"broken cert": {pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}), false},
		"cert":        {cert, true},
		"key, cert":   {append(append([]byte{}, key...), cert...), true},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".pem")
		if err := os.WriteFile(path, tc.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := checkCAFile(path); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	missing := filepath.Join(dir, "missing.pem")
	if err := checkCAFile(missing); err == nil || !strings.Contains(err.Error(), "нет файла") {
		t.Errorf("нет файла: %v", err)
	}
	err := caCheck(caUse{missing, []string{"gitlab.corp"}})
	if err == nil || !strings.Contains(err.Error(), "CORP_CA_FILE") || !strings.Contains(err.Error(), "gitlab.corp") {
		t.Errorf("подсказка doctor: %v", err)
	}
}

var testNow = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

func TestExpires(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Hour:         "истёк",
		30 * time.Minute:   "через 30 мин",
		5 * time.Hour:      "через 5 ч",
		36 * time.Hour:     "через 36 ч",
		6 * 24 * time.Hour: "через 6 д",
	} {
		if got := expires(testNow.Add(d), testNow); !strings.HasPrefix(got, "истекает "+want) && !strings.HasPrefix(got, want) {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

func TestPatWarning(t *testing.T) {
	if w := patWarning("gitlab", time.Time{}, testNow); w != "" {
		t.Errorf("срок неизвестен: %q", w)
	}
	if w := patWarning("gitlab", testNow.Add(30*time.Hour), testNow); w != "" {
		t.Errorf("больше суток: %q", w)
	}
	for _, at := range []time.Time{testNow.Add(5 * time.Hour), testNow.Add(-time.Hour)} {
		w := patWarning("gitlab", at, testNow)
		if !strings.Contains(w, "токен gitlab") || !strings.Contains(w, "box rotate") || !strings.Contains(w, "перезапустите машины") {
			t.Errorf("%v: %q", at, w)
		}
	}
}

// fakeExpiry is a corporate GitLab that answers the expiry of a token named
// "until-<date>" and refuses any other token.
func fakeExpiry(t *testing.T) (*config.Config, func()) {
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("PRIVATE-TOKEN")
		if r.URL.Path != "/api/v4/personal_access_tokens/self" || !strings.HasPrefix(tok, "until-") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"expires_at":"` + strings.TrimPrefix(tok, "until-") + `"}`))
	}))
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	// Built directly: a config file would not accept a host with a port.
	cfg := &config.Config{DNS: config.DNS{Listen: "127.0.0.1:5353"}, Services: map[string]config.Service{
		"gitlab": {Host: strings.TrimPrefix(srv.URL, "https://"), DNS: "corp", Secret: "gitlab", UpstreamCA: ca, Rotate: "gitlab-pat"},
		"jira":   {Host: "jira.corp", DNS: "corp", Secret: "jira"},
	}}
	return cfg, srv.Close
}

// box machine up of a running machine: the token the machine holds runs out within a day.
func TestExpiringPATs(t *testing.T) {
	cfg, done := fakeExpiry(t)
	defer done()
	for token, warn := range map[string]bool{
		"until-2026-11-19": true,  // midnight UTC: 12 hours left
		"until-2026-11-25": false, // a week
		"revoked":          false, // unknown expiry: rotation and the check after the session report it
	} {
		got := expiringPATs(cfg, memStore{"gitlab": token, "jira": "until-2026-11-19"}, testNow)
		if (len(got) == 1) != warn || len(got) > 1 {
			t.Errorf("%s: %q", token, got)
		}
		if strings.Contains(strings.Join(got, ""), token) {
			t.Errorf("%s: токен в предупреждении", token)
		}
	}
	if got := expiringPATs(cfg, memStore{}, testNow); got != nil {
		t.Errorf("без токена: %q", got)
	}
}

func TestPatCheck(t *testing.T) {
	cfg, done := fakeExpiry(t)
	defer done()
	svc := cfg.Services["gitlab"]
	client := gitlabClient(cfg, svc)
	for _, tc := range []struct {
		token string
		busy  bool
		ok    bool
	}{
		{"until-2026-11-25", true, true},
		{"until-2026-11-19", false, true}, // the next start of box rotates it
		{"until-2026-11-19", true, false}, // the running VMs lose GitLab tonight
		{"revoked", false, false},
	} {
		name, err := patCheck(client, svc, tc.token, tc.busy, testNow)
		if (err == nil) != tc.ok {
			t.Errorf("%s busy=%v: %s: %v", tc.token, tc.busy, name, err)
		}
		if strings.Contains(name, tc.token) || err != nil && strings.Contains(err.Error(), tc.token) {
			t.Errorf("%s: токен в выводе doctor: %s %v", tc.token, name, err)
		}
		if tc.ok && !strings.Contains(name, "истекает через") {
			t.Errorf("%s: нет срока: %s", tc.token, name)
		}
	}
}

func TestLoginCheck(t *testing.T) {
	cfg := testConfig(t)
	svc := cfg.Services["chatgpt"]
	login := func(exp time.Time) string {
		claims, _ := json.Marshal(map[string]any{"exp": exp.Unix()})
		access := "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(claims) + ".c2ln"
		data, _ := json.Marshal(map[string]string{"access_token": access, "refresh_token": "refresh"})
		return string(data)
	}
	if _, ok, err := loginCheck(svc, memStore{}, true, testNow); ok || err != nil {
		t.Errorf("нет входа: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := loginCheck(cfg.Services["gitlab"], memStore{"gitlab": "x"}, true, testNow); ok {
		t.Error("у статического секрета нет срока")
	}
	for _, tc := range []struct {
		exp  time.Duration
		busy bool
		ok   bool
	}{
		{72 * time.Hour, true, true},
		{6 * time.Hour, false, true}, // box refreshes it at the next start
		{6 * time.Hour, true, false},
	} {
		store := memStore{"codex": login(testNow.Add(tc.exp))}
		name, ok, err := loginCheck(svc, store, tc.busy, testNow)
		if !ok || (err == nil) != tc.ok || !strings.Contains(name, "истекает через") {
			t.Errorf("%v busy=%v: %s ok=%v err=%v", tc.exp, tc.busy, name, ok, err)
		}
		if strings.Contains(name, "eyJ") || strings.Contains(name, "refresh") {
			t.Errorf("токен в выводе doctor: %s", name)
		}
	}
	if _, ok, err := loginCheck(svc, memStore{"codex": "{"}, false, testNow); !ok || err == nil {
		t.Errorf("повреждённый вход: ok=%v err=%v", ok, err)
	}
}
