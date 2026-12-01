package gitlab

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type memStore map[string]string

func (m memStore) Get(n string) (string, error) { return m[n], nil }
func (m memStore) Set(n, v string) error        { m[n] = v; return nil }

func fakeGitLab(t *testing.T, calls *int) *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/personal_access_tokens/self" && r.Method == http.MethodGet {
			// The token name stands for its expiry date in these tests.
			w.Write([]byte(`{"expires_at":"` + strings.TrimPrefix(r.Header.Get("PRIVATE-TOKEN"), "until-") + `"}`))
			return
		}
		if r.URL.Path == "/api/v4/user" {
			fakeUser(w, r)
			return
		}
		*calls++ // rotations only: they are what revokes a token
		if r.URL.Path != "/api/v4/personal_access_tokens/self/rotate" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if tok := r.Header.Get("PRIVATE-TOKEN"); tok != "old" && !strings.HasPrefix(tok, "until-") {
			http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
			return
		}
		_ = r.ParseForm()
		if r.Form.Get("expires_at") != "2026-11-24" {
			t.Errorf("expires_at = %q", r.Form.Get("expires_at"))
		}
		w.Write([]byte(`{"token":"new","expires_at":"2026-11-24"}`))
	}))
}

// fakeUser answers GET /user: "old" is the agent's token, "personal" a
// developer's own PAT, "admin" an administrator's.
func fakeUser(w http.ResponseWriter, r *http.Request) {
	tok := r.Header.Get("PRIVATE-TOKEN")
	if strings.HasPrefix(tok, "until-") {
		tok = "old" // agent tokens named after their expiry date
	}
	switch tok {
	case "old":
		w.Write([]byte(`{"username":"agent-ivanov","is_admin":false}`))
	case "personal":
		w.Write([]byte(`{"username":"ivanov","is_admin":false}`))
	case "admin":
		w.Write([]byte(`{"username":"agent-root","is_admin":true}`))
	default:
		http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
	}
}

func rotator(t *testing.T, srv *httptest.Server, store memStore) *Rotator {
	return &Rotator{
		Host:     strings.TrimPrefix(srv.URL, "https://"),
		Secret:   "gitlab",
		StateDir: t.TempDir(),
		Store:    store,
		Client:   srv.Client(),
		Now:      func() time.Time { return time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC) },
	}
}

func TestRotatesOncePerDay(t *testing.T) {
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	store := memStore{"gitlab": "old"}
	r := rotator(t, srv, store)

	changed, err := r.RotateIfDue()
	if err != nil || !changed || store["gitlab"] != "new" {
		t.Fatalf("first rotation: changed=%v err=%v token=%q", changed, err, store["gitlab"])
	}
	changed, err = r.RotateIfDue()
	if err != nil || changed || calls != 1 {
		t.Fatalf("second rotation same day: changed=%v err=%v calls=%d", changed, err, calls)
	}
}

func TestSkipsWhileOtherSessionsRun(t *testing.T) {
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	store := memStore{"gitlab": "old"}
	r := rotator(t, srv, store)
	r.Busy = func() bool { return true }

	changed, err := r.RotateIfDue()
	if err != nil || changed || calls != 0 || store["gitlab"] != "old" {
		t.Fatalf("busy: changed=%v err=%v calls=%d token=%q", changed, err, calls, store["gitlab"])
	}
}

// A machine may run for days: a token about to expire is rotated anyway,
// otherwise it expires and has to be replaced by hand.
func TestRotatesWhileBusyWhenTokenIsAboutToExpire(t *testing.T) {
	for token, want := range map[string]bool{"until-2026-11-18": true, "until-2026-11-22": false, "old": false} {
		calls := 0
		srv := fakeGitLab(t, &calls)
		store := memStore{"gitlab": token}
		r := rotator(t, srv, store)
		r.Busy = func() bool { return true }
		changed, err := r.RotateIfDue()
		if err != nil || changed != want || r.Interrupted != want {
			t.Errorf("%s: changed=%v interrupted=%v err=%v, want %v", token, changed, r.Interrupted, err, want)
		}
		srv.Close()
	}
}

func TestKeepsTokenOnFailure(t *testing.T) {
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	store := memStore{"gitlab": "revoked"}
	r := rotator(t, srv, store)

	if _, err := r.RotateIfDue(); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
	if store["gitlab"] != "revoked" {
		t.Fatalf("token changed on failure: %q", store["gitlab"])
	}
}

// A failing Keychain write must be detected before GitLab revokes the old token.
type readOnlyStore struct{ memStore }

func (readOnlyStore) Set(string, string) error { return errors.New("keychain недоступен") }

func TestKeychainWriteFailureDoesNotRevokeToken(t *testing.T) {
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	store := readOnlyStore{memStore{"gitlab": "old"}}
	r := &Rotator{
		Host: strings.TrimPrefix(srv.URL, "https://"), Secret: "gitlab", StateDir: t.TempDir(),
		Store: store, Client: srv.Client(),
		Now: func() time.Time { return time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC) },
	}
	changed, err := r.RotateIfDue()
	if err == nil || changed {
		t.Fatalf("changed=%v err=%v, ожидалась ошибка", changed, err)
	}
	if calls != 0 {
		t.Fatalf("GitLab вызван %d раз: старый токен отозван при неработающем Keychain", calls)
	}
}

// Rotation revokes the token: a personal PAT stored by mistake must survive.
func TestDoesNotRotatePersonalToken(t *testing.T) {
	for _, tc := range []struct{ token, agentUser string }{
		{"personal", ""},
		{"admin", ""},
		{"old", "ivanov-bot"}, // agent_user set: the prefix alone is not enough
	} {
		calls := 0
		srv := fakeGitLab(t, &calls)
		store := memStore{"gitlab": tc.token}
		r := rotator(t, srv, store)
		r.AgentUser = tc.agentUser
		changed, err := r.RotateIfDue()
		srv.Close()
		if !errors.Is(err, ErrNotAgent) || changed || calls != 0 || store["gitlab"] != tc.token {
			t.Errorf("%s/%q: changed=%v err=%v calls=%d", tc.token, tc.agentUser, changed, err, calls)
		}
	}
}

func TestRotatesConfiguredAgentUser(t *testing.T) {
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	store := memStore{"gitlab": "old"}
	r := rotator(t, srv, store)
	r.AgentUser = "agent-ivanov"
	if changed, err := r.RotateIfDue(); err != nil || !changed || calls != 1 {
		t.Fatalf("changed=%v err=%v calls=%d", changed, err, calls)
	}
}

func TestCheckAgent(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(fakeUser))
	host := strings.TrimPrefix(srv.URL, "https://")
	if user, err := CheckAgent(srv.Client(), host, "old", ""); err != nil || user != "agent-ivanov" {
		t.Errorf("агент: user=%q err=%v", user, err)
	}
	if _, err := CheckAgent(srv.Client(), host, "personal", ""); !errors.Is(err, ErrNotAgent) {
		t.Errorf("личный: err=%v", err)
	}
	if _, err := CheckAgent(srv.Client(), host, "admin", ""); !errors.Is(err, ErrNotAgent) {
		t.Errorf("админ: err=%v", err)
	}
	if _, err := CheckAgent(srv.Client(), host, "personal", "ivanov"); err != nil {
		t.Errorf("agent_user=ivanov: err=%v", err)
	}
	if _, err := CheckAgent(srv.Client(), host, "revoked", ""); err == nil || errors.Is(err, ErrNotAgent) || errors.Is(err, ErrUnreachable) {
		t.Errorf("401: err=%v", err)
	}
	srv.Close()
	if _, err := CheckAgent(srv.Client(), host, "old", ""); !errors.Is(err, ErrUnreachable) {
		t.Errorf("сервер остановлен: err=%v", err)
	}
}

func TestExpiry(t *testing.T) {
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	if got, err := Expiry(srv.Client(), host, "until-2026-11-18"); err != nil || !got.Equal(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("got %v err %v", got, err)
	}
	if _, err := Expiry(srv.Client(), host, "old"); err == nil {
		t.Error("ответ без даты: ожидалась ошибка")
	}
}

// While Busy the rotator learns the expiry anyway; box shows it instead of asking again.
func TestBusyRotatorReportsExpiry(t *testing.T) {
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	r := rotator(t, srv, memStore{"gitlab": "until-2026-11-22"})
	r.Busy = func() bool { return true }
	if changed, err := r.RotateIfDue(); err != nil || changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if !r.Expires.Equal(time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("Expires = %v", r.Expires)
	}
}
