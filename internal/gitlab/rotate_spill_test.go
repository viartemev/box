package gitlab

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"box/internal/keychain"
)

// flakyStore refuses fails writes in a row after the first one (the
// pre-check write passes).
type flakyStore struct {
	memStore
	writes, fails *int
}

func (s flakyStore) Set(k, v string) error {
	if *s.writes++; *s.writes > 1 && *s.fails > 0 {
		*s.fails--
		return errors.New("keychain заблокирован")
	}
	return s.memStore.Set(k, v)
}

func noRetryDelays(t *testing.T) {
	old := keychain.RetryDelays
	keychain.RetryDelays = []time.Duration{0, 0, 0}
	t.Cleanup(func() { keychain.RetryDelays = old })
}

// A Keychain that refuses the new token for a moment gets it on a retry.
func TestNewTokenSavedOnRetry(t *testing.T) {
	noRetryDelays(t)
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	writes, fails := 0, 2
	store := flakyStore{memStore{"gitlab": "old"}, &writes, &fails}
	r := rotator(t, srv, store.memStore)
	r.Store = store
	if changed, err := r.RotateIfDue(); err != nil || !changed || store.memStore["gitlab"] != "new" {
		t.Fatalf("changed=%v err=%v token=%q", changed, err, store.memStore["gitlab"])
	}
}

// GitLab has revoked the old token: when the Keychain keeps refusing the new
// one, it goes to a file only the user can read, and the message says where.
func TestNewTokenSpilledWhenKeychainRefuses(t *testing.T) {
	noRetryDelays(t)
	calls := 0
	srv := fakeGitLab(t, &calls)
	defer srv.Close()
	writes, fails := 0, 100
	store := flakyStore{memStore{"gitlab": "old"}, &writes, &fails}
	r := rotator(t, srv, store.memStore)
	r.Store = store
	_, err := r.RotateIfDue()
	if err == nil {
		t.Fatal("ошибка Keychain проглочена")
	}
	files, _ := filepath.Glob(filepath.Join(r.StateDir, "unsaved-gitlab-*"))
	if len(files) != 1 {
		t.Fatalf("файл с токеном: %v (%v)", files, err)
	}
	data, _ := os.ReadFile(files[0])
	fi, _ := os.Stat(files[0])
	if string(data) != "new\n" || fi.Mode().Perm() != 0o600 {
		t.Errorf("файл %s: %q %v", files[0], data, fi.Mode())
	}
	if !strings.Contains(err.Error(), "box login gitlab < "+files[0]) || strings.Contains(err.Error(), "токен: new") {
		t.Errorf("сообщение: %v", err)
	}
}

// The rotation request went out and the answer was lost: box asks GitLab
// whether the old token still works and says so.
func TestLostRotationAnswer(t *testing.T) {
	for _, revoke := range []bool{true, false} {
		revoked := false
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v4/user":
				fakeUser(w, r)
			case r.URL.Path == "/api/v4/personal_access_tokens/self/rotate":
				revoked = revoke
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
			case revoked:
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.Write([]byte(`{"expires_at":"2026-11-20"}`))
			}
		}))
		store := memStore{"gitlab": "old"}
		r := rotator(t, srv, store)
		_, err := r.RotateIfDue()
		srv.Close()
		want := "Старый токен gitlab жив"
		if revoke {
			want = "старый токен gitlab отозван"
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("revoke=%v: %v", revoke, err)
		}
	}
}

// A 5xx to the rotation request (a gateway timeout in front of GitLab) is a
// lost answer too: GitLab may have rotated the token behind it.
func TestRotationServerErrorChecksOldToken(t *testing.T) {
	for _, revoke := range []bool{true, false} {
		revoked := false
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/v4/user":
				fakeUser(w, r)
			case r.URL.Path == "/api/v4/personal_access_tokens/self/rotate":
				revoked = revoke
				http.Error(w, "upstream timed out", http.StatusGatewayTimeout)
			case revoked:
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.Write([]byte(`{"expires_at":"2026-11-20"}`))
			}
		}))
		store := memStore{"gitlab": "old"}
		r := rotator(t, srv, store)
		changed, err := r.RotateIfDue()
		srv.Close()
		want := "Старый токен gitlab жив"
		if revoke {
			want = "старый токен gitlab отозван"
		}
		if changed || err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "504") {
			t.Errorf("revoke=%v: changed=%v err=%v", revoke, changed, err)
		}
		if store["gitlab"] != "old" {
			t.Errorf("revoke=%v: токен в хранилище изменён: %q", revoke, store["gitlab"])
		}
	}
}

// A 401 while sessions run is a dead token, not "not due yet".
func TestBusyDeadTokenIsReported(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	r := rotator(t, srv, memStore{"gitlab": "old"})
	r.Busy = func() bool { return true }
	changed, err := r.RotateIfDue()
	if changed || !errors.Is(err, ErrTokenDead) || !strings.Contains(err.Error(), "box login gitlab") {
		t.Errorf("changed=%v err=%v", changed, err)
	}
}

// box login takes the rotation lock: it waits for a rotation in progress.
func TestLockRotationExcludes(t *testing.T) {
	dir := t.TempDir()
	unlock, err := LockRotation(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan bool)
	go func() {
		u, err := LockRotation(dir)
		if err == nil {
			u()
		}
		got <- err == nil
	}()
	select {
	case <-got:
		t.Fatal("второй захват прошёл при занятой блокировке")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	if !<-got {
		t.Error("после снятия блокировки захват не прошёл")
	}
}
