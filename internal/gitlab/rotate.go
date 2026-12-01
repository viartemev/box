// Package gitlab keeps the agent's GitLab token short-lived: at most once a
// day, when box starts, it rotates the token through
// POST /personal_access_tokens/self/rotate, which revokes the old token and
// returns a new one with a short expiry.
package gitlab

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"box/internal/keychain"
)

// Lifetime of a rotated token. box rotates only when it starts, so the token
// must outlive the days box is not used: with 2 days a token issued on Friday
// expired on Sunday, and an expired token cannot be rotated — Monday began with
// a new PAT made by hand. A week covers weekends and short holidays.
const LifetimeDays = 7

// A token this close to expiry is rotated even while other sessions use it:
// they lose GitLab until restarted, but waiting would lose the token for good.
const urgent = 48 * time.Hour

type Store interface {
	Get(name string) (string, error)
	Set(name, value string) error
}

type Rotator struct {
	Host     string // gitlab.example.com
	Secret   string // keychain entry name
	StateDir string
	Store    Store
	Client   *http.Client
	Now      func() time.Time
	// Busy reports whether other sessions may be using the current token.
	Busy func() bool
	// AgentUser is the agent's GitLab username; empty means any agent-* account.
	AgentUser string
	// Interrupted is set when the token was rotated while Busy: the running
	// sessions hold the revoked token.
	Interrupted bool
	// Expires is the current token's expiry when RotateIfDue had to ask GitLab
	// for it (only while Busy), zero otherwise.
	Expires time.Time
}

// RotateIfDue rotates the token unless it was already rotated today or another
// session is running. It returns true if the token changed.
func (r *Rotator) RotateIfDue() (bool, error) {
	// Two sessions rotating at once would leave one with a revoked token.
	unlock, err := LockRotation(r.StateDir)
	if err != nil {
		return false, err
	}
	defer unlock()

	stamp := filepath.Join(r.StateDir, "rotated-"+r.Secret)
	today := r.Now().Format(time.DateOnly)
	if last, _ := os.ReadFile(stamp); strings.TrimSpace(string(last)) == today {
		return false, nil
	}
	current, err := r.Store.Get(r.Secret)
	if err != nil {
		return false, err
	}
	if r.Busy != nil && r.Busy() {
		// A long-lived bb machine keeps box busy for days. Leave the token alone
		// unless it is about to expire; an unknown expiry is not a reason to revoke.
		expires, err := Expiry(r.Client, r.Host, current)
		r.Expires = expires
		if errors.Is(err, ErrTokenDead) {
			// Not "not due": the sessions already hold a dead token, and only a
			// new PAT brings GitLab back.
			return false, fmt.Errorf("%w; нужен новый PAT учётки агента: box login %s", err, r.Secret)
		}
		if err != nil || expires.Sub(r.Now()) > urgent {
			return false, nil
		}
		r.Interrupted = true
	}
	// Rotation revokes the token. If someone stored a personal PAT, its owner
	// would lose it for good, so only an agent's account is ever rotated.
	if _, err := CheckAgent(r.Client, r.Host, current, r.AgentUser); err != nil {
		if errors.Is(err, ErrNotAgent) {
			return false, fmt.Errorf("%w; токен %s не перевыпускаю. Положите PAT учётки агента: box login %s", err, r.Secret, r.Secret)
		}
		return false, fmt.Errorf("ротация токена GitLab: не удалось проверить учётку: %w", err)
	}
	// GitLab revokes the old token as soon as it issues a new one. Check that the
	// store accepts writes first, so a locked or broken Keychain cannot leave us
	// with a revoked token and nowhere to put the new one.
	if err := r.Store.Set(r.Secret, current); err != nil {
		return false, fmt.Errorf("запись в Keychain не проходит (%v); токен %s не перевыпущен", err, r.Secret)
	}
	token, err := r.rotate(current)
	if errors.Is(err, errNoAnswer) {
		// The request may have reached GitLab: then the old token is revoked and
		// the new one is lost with the answer. Say which of the two it is.
		return false, r.afterLostAnswer(err, current)
	}
	if err != nil {
		return false, err
	}
	if err := keychain.SetRetry(r.Store, r.Secret, token); err != nil {
		return false, r.spill(err, token)
	}
	return true, os.WriteFile(stamp, []byte(today+"\n"), 0o600)
}

// LockRotation takes the lock that rotation holds. box login of a rotated
// secret takes it too: a rotation running meanwhile would otherwise revoke the
// token just typed in, or store its own successor over it.
func LockRotation(stateDir string) (unlock func(), err error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(stateDir, "rotate.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		lock.Close()
		return nil, err
	}
	return func() { lock.Close() }, nil
}

// spill keeps the new token when the Keychain refused it even after retries:
// GitLab has already revoked the old one, so this copy is the only one.
func (r *Rotator) spill(setErr error, token string) error {
	path, err := keychain.Spill(r.StateDir, r.Secret, token+"\n")
	if err != nil {
		// Nowhere to keep it: the terminal is the last place it can go, or the
		// agent's account needs a new PAT made by hand.
		return fmt.Errorf("новый токен %s не сохранился в Keychain (%v) и в файл (%v); старый уже отозван.\n  Новый токен: %s\n  Сохраните его: box login %s", r.Secret, setErr, err, token, r.Secret)
	}
	return fmt.Errorf(`новый токен %[1]s не сохранился в Keychain (%[2]v); старый уже отозван.
  Новый токен — в файле %[3]s (читать его можете только вы). Сохраните и удалите файл:
    box login %[1]s < %[3]s && rm %[3]s`, r.Secret, setErr, path)
}

// afterLostAnswer explains a rotation whose answer never came, after asking
// GitLab whether the old token still works.
func (r *Rotator) afterLostAnswer(rotErr error, current string) error {
	alive, err := TokenAlive(r.Client, r.Host, current)
	switch {
	case err != nil:
		return fmt.Errorf("%w. Жив ли старый токен, проверить не удалось (%v): если GitLab его больше не принимает, нужен новый PAT: box login %s", rotErr, err, r.Secret)
	case alive:
		return fmt.Errorf("%w. Старый токен %s жив, перевыпуск повторится при следующем запуске", rotErr, r.Secret)
	}
	return fmt.Errorf("%w. GitLab перевыпустил токен, но ответ потерян: старый токен %s отозван, новый не получен. Нужен новый PAT учётки агента: box login %s", rotErr, r.Secret, r.Secret)
}

// errNoAnswer marks a rotation request that GitLab may have carried out
// without box getting the new token.
var errNoAnswer = errors.New("ответ GitLab не получен")

// ErrTokenDead: GitLab answered 401, the token is revoked or expired.
var ErrTokenDead = errors.New("GitLab не принимает токен: он отозван или истёк")

// Expiry asks GitLab when the token expires (midnight UTC of expires_at).
func Expiry(client *http.Client, host, token string) (time.Time, error) {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://%s/api/v4/personal_access_tokens/self", host), nil)
	if err != nil {
		return time.Time{}, err
	}
	req.Header.Set("PRIVATE-TOKEN", token)
	resp, err := do(client, req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	var out struct {
		ExpiresAt string `json:"expires_at"`
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return time.Time{}, ErrTokenDead
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out) != nil {
		return time.Time{}, fmt.Errorf("срок токена GitLab: %s", resp.Status)
	}
	return time.Parse(time.DateOnly, out.ExpiresAt)
}

func (r *Rotator) rotate(current string) (string, error) {
	expires := r.Now().AddDate(0, 0, LifetimeDays).Format(time.DateOnly)
	u := fmt.Sprintf("https://%s/api/v4/personal_access_tokens/self/rotate", r.Host)
	req, err := http.NewRequest(http.MethodPost, u, strings.NewReader(url.Values{"expires_at": {expires}}.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("PRIVATE-TOKEN", current)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := do(r.Client, req)
	if errors.Is(err, ErrRedirect) {
		return "", fmt.Errorf("ротация токена GitLab: %w", err)
	}
	if err != nil {
		// A timeout or a dropped connection says nothing about whether GitLab
		// got the request: it may have revoked the token already.
		return "", fmt.Errorf("ротация токена GitLab: %w: %v", errNoAnswer, err)
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 500 {
		// A 502 or 504 from the balancer, or a 500 after the transaction: GitLab
		// may have rotated the token all the same. As good as no answer.
		return "", fmt.Errorf("ротация токена GitLab: %w: %s", errNoAnswer, resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ротация токена GitLab: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); rerr != nil || err != nil || out.Token == "" {
		// 200 means the old token is gone; without the new one in hand that is a lost answer.
		return "", fmt.Errorf("ротация токена GitLab: %w: в ответе нет токена", errNoAnswer)
	}
	return out.Token, nil
}
