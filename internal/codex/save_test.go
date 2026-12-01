package codex

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"box/internal/keychain"
)

// failingStore refuses every write after the first allowed ones.
type failingStore struct {
	memStore
	allowed *int
}

func (s failingStore) Set(k, v string) error {
	if *s.allowed <= 0 {
		return errors.New("keychain заблокирован")
	}
	*s.allowed--
	return s.memStore.Set(k, v)
}

func status(code int, body string, calls *int) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		*calls++
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: bodyOf(body), Header: http.Header{}}, nil
	})}
}

func noDelays(t *testing.T) {
	old := keychain.RetryDelays
	keychain.RetryDelays = []time.Duration{0, 0}
	t.Cleanup(func() { keychain.RetryDelays = old })
}

// The single-use refresh token is not spent while the store cannot take the result.
func TestRefreshNotSpentWhenStoreIsReadOnly(t *testing.T) {
	allowed := 0
	s := failingStore{store(jwt(map[string]any{"exp": now.Add(time.Hour).Unix()})), &allowed}
	calls := 0
	if _, _, err := Session(s, "codex", status(200, `{}`, &calls), now); err == nil || calls != 0 {
		t.Fatalf("err=%v, запросов на обновление: %d", err, calls)
	}
}

// The store accepted the pre-check but refuses the refreshed login: it goes to
// a 0600 file in auth.json format that box login codex imports.
func TestRefreshedLoginSpilled(t *testing.T) {
	noDelays(t)
	dir := t.TempDir()
	old := SpillDir
	SpillDir = func() string { return dir }
	t.Cleanup(func() { SpillDir = old })
	allowed := 1
	s := failingStore{store(jwt(map[string]any{"exp": now.Add(time.Hour).Unix()})), &allowed}
	fresh := jwt(map[string]any{"exp": now.Add(10 * 24 * time.Hour).Unix()})
	calls := 0
	_, _, err := Session(s, "codex", status(200, `{"access_token":"`+fresh+`","refresh_token":"refresh-2"}`, &calls), now)
	files, _ := filepath.Glob(filepath.Join(dir, "unsaved-codex-*"))
	if err == nil || len(files) != 1 || !strings.Contains(err.Error(), "box login codex "+files[0]) {
		t.Fatalf("err=%v files=%v", err, files)
	}
	if fi, _ := os.Stat(files[0]); fi.Mode().Perm() != 0o600 {
		t.Errorf("права файла: %v", fi.Mode())
	}
	back := memStore{}
	got, err := Import(back, "codex", files[0])
	if err != nil || got.RefreshToken != "refresh-2" || got.AccessToken != fresh {
		t.Errorf("box login codex из файла: %+v %v", got, err)
	}
}

// 400/401: the login is dead; 429/5xx: try later, the stored login is intact.
func TestRefreshErrorsSaySpentOrTransient(t *testing.T) {
	for code, want := range map[int]string{
		400: "войдите заново", 401: "войдите заново",
		429: "повторите позже", 503: "повторите позже",
	} {
		s := store(jwt(map[string]any{"exp": now.Add(time.Hour).Unix()}))
		before := s["codex"]
		calls := 0
		_, _, err := Session(s, "codex", status(code, `{"error":"x"}`, &calls), now)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%d: %v", code, err)
		}
		if s["codex"] != before {
			t.Errorf("%d: сохранённый вход изменён", code)
		}
	}
}

// A redirect would carry the refresh token in the body to another host.
func TestRefreshDoesNotFollowRedirect(t *testing.T) {
	var hosts []string
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		h := http.Header{"Location": {"https://evil.example.com/token"}}
		return &http.Response{StatusCode: 307, Status: "307 Temporary Redirect", Body: bodyOf(""), Header: h, Request: r}, nil
	})}
	s := store(jwt(map[string]any{"exp": now.Add(time.Hour).Unix()}))
	_, _, err := Session(s, "codex", client, now)
	if err == nil || !strings.Contains(err.Error(), "evil.example.com") || len(hosts) != 1 {
		t.Errorf("err=%v запросы на %v", err, hosts)
	}
}

type countingLock struct {
	memStore
	locks *int
}

func (c countingLock) Lock() (func(), error) { *c.locks++; return func() {}, nil }

// Import takes the same lock as Session.
func TestImportTakesLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	data, _ := json.Marshal(map[string]any{"tokens": Tokens{RefreshToken: "r", AccessToken: "a", IDToken: "i"}})
	os.WriteFile(path, data, 0o600)
	locks := 0
	if _, err := Import(countingLock{memStore{}, &locks}, "codex", path); err != nil || locks != 1 {
		t.Errorf("err=%v блокировок=%d", err, locks)
	}
}
