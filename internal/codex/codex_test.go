package codex

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memStore map[string]string

func (m memStore) Get(n string) (string, error) { return m[n], nil }
func (m memStore) Set(n, v string) error        { m[n] = v; return nil }

func jwt(claims map[string]any) string {
	p, _ := json.Marshal(claims)
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(p) + ".c2lnbmF0dXJl"
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(body string) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: bodyOf(body), Header: http.Header{}}, nil
	})}
}

func bodyOf(s string) *readCloser { return &readCloser{strings.NewReader(s)} }

type readCloser struct{ *strings.Reader }

func (readCloser) Close() error { return nil }

var now = time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

func store(access string) memStore {
	t, _ := json.Marshal(Tokens{
		IDToken:      jwt(map[string]any{"email": "dev@example.com"}),
		AccessToken:  access,
		RefreshToken: "refresh-1",
		AccountID:    "acc-1",
	})
	return memStore{"codex": string(t)}
}

func TestFreshTokenIsNotRefreshed(t *testing.T) {
	access := jwt(map[string]any{"exp": now.Add(5 * 24 * time.Hour).Unix()})
	s := store(access)
	called := false
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, nil
	})}
	got, env, err := Session(s, "codex", client, now)
	if err != nil || got != access || called {
		t.Fatalf("got=%q err=%v called=%v", got, err, called)
	}
	if !strings.Contains(strings.Join(env, " "), "BOX_CODEX_ACCOUNT_ID=acc-1") {
		t.Errorf("env = %v", env)
	}
	id := strings.TrimPrefix(env[0], "BOX_CODEX_ID_TOKEN=")
	if strings.Contains(id, "c2lnbmF0dXJl") || !strings.HasSuffix(id, ".unsigned") {
		t.Errorf("id_token в VM должен быть без подписи: %s", id)
	}
}

func TestExpiringTokenIsRefreshedAndRotated(t *testing.T) {
	s := store(jwt(map[string]any{"exp": now.Add(time.Hour).Unix()}))
	fresh := jwt(map[string]any{"exp": now.Add(10 * 24 * time.Hour).Unix()})
	got, _, err := Session(s, "codex", reply(`{"access_token":"`+fresh+`","refresh_token":"refresh-2"}`), now)
	if err != nil || got != fresh {
		t.Fatalf("got=%q err=%v", got, err)
	}
	var saved Tokens
	json.Unmarshal([]byte(s["codex"]), &saved)
	if saved.RefreshToken != "refresh-2" || saved.AccessToken != fresh {
		t.Errorf("новые токены не сохранены: %+v", saved)
	}
}

type lockedStore struct {
	memStore
	mu sync.Mutex
}

func (l *lockedStore) Lock() (func(), error) { l.mu.Lock(); return l.mu.Unlock, nil }

// Two sessions starting together must spend the single-use refresh token once.
func TestConcurrentSessionsRefreshOnce(t *testing.T) {
	s := &lockedStore{memStore: store(jwt(map[string]any{"exp": now.Add(time.Hour).Unix()}))}
	fresh := jwt(map[string]any{"exp": now.Add(10 * 24 * time.Hour).Unix()})
	var refreshes atomic.Int32
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if refreshes.Add(1) > 1 || !strings.Contains(string(body), "refresh-1") {
			return &http.Response{StatusCode: 401, Body: bodyOf(`{}`), Header: http.Header{}}, nil
		}
		time.Sleep(20 * time.Millisecond) // let the other session reach the lock
		return &http.Response{StatusCode: 200, Body: bodyOf(`{"access_token":"` + fresh + `","refresh_token":"refresh-2"}`), Header: http.Header{}}, nil
	})}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, _, err := Session(s, "codex", client, now); err != nil || got != fresh {
				t.Errorf("got=%q err=%v", got, err)
			}
		}()
	}
	wg.Wait()
	if n := refreshes.Load(); n != 1 {
		t.Errorf("refresh-токен потрачен %d раз", n)
	}
}

func TestAccessExpiry(t *testing.T) {
	exp := now.Add(6 * time.Hour).Truncate(time.Second)
	if got, err := AccessExpiry(store(jwt(map[string]any{"exp": exp.Unix()})), "codex"); err != nil || !got.Equal(exp) {
		t.Errorf("got %v err %v, want %v", got, err, exp)
	}
	if _, err := AccessExpiry(store("not-a-jwt"), "codex"); err == nil {
		t.Error("токен без exp: ожидалась ошибка")
	}
	if _, err := AccessExpiry(memStore{"codex": "{"}, "codex"); err == nil {
		t.Error("повреждённый вход: ожидалась ошибка")
	}
}
