// Package codex keeps a ChatGPT ("Sign in with ChatGPT") login for Codex on the
// host. The VM gets a placeholder access token and an unsigned copy of the
// id_token claims; the refresh token never leaves the host.
//
// Codex inside the VM cannot refresh: the refresh token is a stub, and the
// access token is a placeholder, not a JWT. auth.json gets last_refresh = VM
// start: without it Codex 0.169 treats the login as stale and sends no
// Authorization header at all (verified: only chatgpt-account-id goes out).
package codex

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"box/internal/keychain"
)

const (
	clientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	tokenURL = "https://auth.openai.com/oauth/token"
	// Refresh when the access token has less than this left.
	refreshMargin = 24 * time.Hour
)

type Tokens struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
}

type Store interface {
	Get(name string) (string, error)
	Set(name, value string) error
}

// Locker is an optional part of a Store: an exclusive lock across box
// processes. The refresh token is single-use: two sessions starting at once
// would both spend it, the second refresh would fail and the saved login would
// be dead. Under the lock the second session finds the token already renewed.
type Locker interface {
	Lock() (unlock func(), err error)
}

// lock takes the Locker lock of the store, if it has one.
func lock(store Store) (unlock func(), err error) {
	l, ok := store.(Locker)
	if !ok {
		return func() {}, nil
	}
	unlock, err = l.Lock()
	if err != nil {
		return nil, fmt.Errorf("блокировка входа Codex: %w", err)
	}
	return unlock, nil
}

// Import reads a host Codex login (~/.codex/auth.json) into the store. It
// takes the same lock as Session: a session refreshing meanwhile would save
// its tokens over the imported ones, or the other way round.
func Import(store Store, secret, path string) (*Tokens, error) {
	unlock, err := lock(store)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".codex", "auth.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("нет входа Codex на хосте (%s): выполните `codex login`", path)
	}
	var f struct {
		Tokens *Tokens `json:"tokens"`
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Tokens == nil || f.Tokens.RefreshToken == "" {
		return nil, errors.New("в auth.json нет входа через ChatGPT")
	}
	return f.Tokens, save(store, secret, f.Tokens)
}

func load(store Store, secret string) (*Tokens, error) {
	raw, err := store.Get(secret)
	if err != nil {
		return nil, err
	}
	var t Tokens
	if err := json.Unmarshal([]byte(raw), &t); err != nil {
		return nil, fmt.Errorf("секрет %s повреждён: box login %s", secret, secret)
	}
	return &t, nil
}

func save(store Store, secret string, t *Tokens) error {
	data, _ := json.Marshal(t)
	return store.Set(secret, string(data))
}

// Session returns the access token for msb, refreshing it first if it expires
// within a day, and the non-secret VM variables Codex needs.
func Session(store Store, secret string, client *http.Client, now time.Time) (string, []string, error) {
	unlock, err := lock(store)
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	t, err := load(store, secret)
	if err != nil {
		return "", nil, err
	}
	if exp, ok := expiry(t.AccessToken); !ok || exp.Sub(now) < refreshMargin {
		// The refresh token is single-use: once the server answers, the stored
		// one is dead. Check that the store takes writes before spending it, as
		// the GitLab rotator does.
		if err := save(store, secret, t); err != nil {
			return "", nil, fmt.Errorf("запись в Keychain не проходит (%v); токен Codex не обновлён", err)
		}
		if err := refresh(t, client); err != nil {
			return "", nil, err
		}
		data, _ := json.Marshal(t)
		if err := keychain.SetRetry(store, secret, string(data)); err != nil {
			return "", nil, spill(secret, t, err)
		}
	}
	idToken, err := unsignedCopy(t.IDToken)
	if err != nil {
		return "", nil, err
	}
	return t.AccessToken, []string{
		IDTokenEnv + "=" + idToken,
		AccountIDEnv + "=" + t.AccountID,
	}, nil
}

// The VM variables Session sets besides the access token's placeholder; the
// image's codex-auth.sh builds ~/.codex/auth.json from them and requires both.
const (
	IDTokenEnv   = "BOX_CODEX_ID_TOKEN"
	AccountIDEnv = "BOX_CODEX_ACCOUNT_ID"
)

func refresh(t *Tokens, client *http.Client) error {
	body, _ := json.Marshal(map[string]string{
		"client_id": clientID, "grant_type": "refresh_token", "refresh_token": t.RefreshToken,
	})
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	// A 307 or 308 would send the body, refresh token included, to whatever
	// host Location names.
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Post(tokenURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("обновление токена Codex: %w — повторите позже; если ошибка останется, войдите заново: codex login, затем box login codex", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch code := resp.StatusCode; {
	case code == http.StatusOK:
	case code >= 300 && code < 400:
		to := "без Location"
		base, _ := url.Parse(tokenURL)
		if u, err := base.Parse(resp.Header.Get("Location")); err == nil && u.Host != "" {
			to = u.Host
		}
		return fmt.Errorf("обновление токена Codex: %s на %s — refresh-токен туда не отправлен", resp.Status, to)
	case code == http.StatusBadRequest || code == http.StatusUnauthorized:
		// invalid_grant: the refresh token is spent or revoked; only a new login helps.
		return fmt.Errorf("обновление токена Codex: %s — вход больше не действует, войдите заново: codex login, затем box login codex", resp.Status)
	case code == http.StatusTooManyRequests || code >= 500:
		// The server did not take the token: the stored login is still good.
		return fmt.Errorf("обновление токена Codex: %s — временная ошибка сервера, вход не изменён; повторите позже", resp.Status)
	default:
		return fmt.Errorf("обновление токена Codex: %s", resp.Status)
	}
	var out Tokens
	if err := json.Unmarshal(data, &out); err != nil || out.AccessToken == "" {
		return errors.New("обновление токена Codex: в ответе нет access_token")
	}
	t.AccessToken = out.AccessToken
	// The refresh token rotates: the old one is no longer valid.
	if out.RefreshToken != "" {
		t.RefreshToken = out.RefreshToken
	}
	if out.IDToken != "" {
		t.IDToken = out.IDToken
	}
	return nil
}

// SpillDir is where a refreshed login goes when the store refuses it: box's
// state directory. A variable, so that tests can point it elsewhere.
var SpillDir = func() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".box", "state")
}

// spill keeps a refreshed login that the store refused even after retries.
// The server has already spent the old refresh token, so this is the only
// copy; it is written as auth.json, which box login codex imports.
func spill(secret string, t *Tokens, setErr error) error {
	data, _ := json.MarshalIndent(struct {
		Tokens *Tokens `json:"tokens"`
	}{t}, "", "  ")
	path, err := keychain.Spill(SpillDir(), secret, string(data)+"\n")
	if err != nil {
		return fmt.Errorf("обновлённый вход Codex не сохранился в Keychain (%v) и в файл (%v); старый refresh-токен уже потрачен — войдите заново: codex login, затем box login %s", setErr, err, secret)
	}
	return fmt.Errorf(`обновлённый вход Codex не сохранился в Keychain (%[1]v); старый refresh-токен уже потрачен.
  Новый вход — в файле %[2]s (читать его можете только вы). Сохраните и удалите файл:
    box login %[3]s %[2]s && rm %[2]s`, setErr, path, secret)
}

// AccessExpiry returns when the stored access token expires. A running VM keeps
// the token it started with: past this time Codex in it stops working.
func AccessExpiry(store Store, secret string) (time.Time, error) {
	t, err := load(store, secret)
	if err != nil {
		return time.Time{}, err
	}
	exp, ok := expiry(t.AccessToken)
	if !ok {
		return time.Time{}, errors.New("в access-токене Codex нет срока (exp)")
	}
	return exp, nil
}

// expiry reads exp from a JWT without verifying it.
func expiry(jwt string) (time.Time, bool) {
	claims, err := payload(jwt)
	if err != nil {
		return time.Time{}, false
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(claims, &c) != nil || c.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(c.Exp, 0), true
}

// unsignedCopy keeps the id_token claims (email, plan, account) but drops the
// signature, so the VM gets identity data and nothing usable as a credential.
func unsignedCopy(jwt string) (string, error) {
	claims, err := payload(jwt)
	if err != nil {
		return "", fmt.Errorf("id_token Codex: %w", err)
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	return header + "." + base64.RawURLEncoding.EncodeToString(claims) + ".unsigned", nil
}

func payload(jwt string) ([]byte, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, errors.New("не JWT")
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
}
