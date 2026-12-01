package keychain

import (
	"errors"
	"os"
	"time"
)

// ErrNotFound means there is no secret with that name; run `box login <name>`.
var ErrNotFound = errors.New("секрета нет в " + storeName)

// Store is what Retry and the token keepers need: get and set by name.
type Store interface {
	Get(name string) (string, error)
	Set(name, value string) error
}

// RetryDelays are the pauses between attempts of SetRetry. A variable, so that
// tests do not wait.
var RetryDelays = []time.Duration{200 * time.Millisecond, time.Second, 3 * time.Second}

// SetRetry writes the value, retrying a failed write: a Keychain locked for a
// moment (screen lock, a password prompt) must not lose a token that exists
// nowhere else, such as one just rotated on the server.
func SetRetry(store Store, name, value string) error {
	err := store.Set(name, value)
	for _, d := range RetryDelays {
		if err == nil {
			return nil
		}
		time.Sleep(d)
		err = store.Set(name, value)
	}
	return err
}

// Spill keeps a secret the store refused in a new file in dir that only the
// user can read (0600), and returns its path. It is the last resort for a
// token that has no other copy: the server already revoked the old one.
func Spill(dir, name, content string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// CreateTemp makes the file 0600 and never reuses an existing name.
	f, err := os.CreateTemp(dir, "unsaved-"+name+"-*")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o600)
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
