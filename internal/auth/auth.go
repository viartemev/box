// Package auth holds the login schemes that a config cannot describe: a
// subscription whose token is refreshed on the host, a login that is a file
// to import, or a token printed by a command on the host. A service selects
// one by name (services.<name>.auth); everything else is a static secret from
// the Keychain. Drivers are named after the scheme, never after an agent: the
// core of box knows no agent names.
package auth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"box/internal/codex"
)

type Store interface {
	Get(name string) (string, error)
	Set(name, value string) error
}

// Params is what the service's config hands its driver. The driver cannot read
// the config itself: config imports auth to check scheme names.
type Params struct {
	// Command is services.<name>.token_command: argv, run without a shell.
	Command []string
}

type Driver struct {
	// Session returns the value msb substitutes for the secret's placeholder and
	// extra non-secret VM variables. It may refresh the stored login first.
	Session func(store Store, secret string, p Params, now time.Time) (string, []string, error)
	// Login imports a login into the store; args follow `box login <secret>`.
	// It returns what to tell the user afterwards.
	Login func(store Store, secret string, p Params, args []string) (string, error)
	// Expiry reports when the value Session hands out stops working; nil for a
	// scheme without one. It reads the stored login and never refreshes it.
	Expiry func(store Store, secret string) (time.Time, error)
	// Found reports a login on the host that Login can import without arguments.
	Found func() bool
	// Usage is the extra syntax of `box login` for this scheme.
	Usage string
	// Keyless means nothing is kept in the store: Session gets the value anew
	// every time, so there is no login to ask for and nothing to look up.
	Keyless bool
	// VMEnv names the variables Session hands the VM. box doctor's probe has no
	// login to call Session with and gives them stand-ins: the image may
	// require them (codex-auth.sh stops the VM without them).
	VMEnv []string
}

// Command is the scheme whose token is printed by a command on the host.
const Command = "command"

var drivers = map[string]Driver{
	// Short-lived tokens (gcloud auth print-access-token, vault, op read, az):
	// the host's own CLI issues one at the start of every session.
	Command: {
		Session: func(_ Store, _ string, p Params, _ time.Time) (string, []string, error) {
			v, err := runTokenCommand(p.Command)
			return v, nil, err
		},
		Login: func(_ Store, secret string, p Params, _ []string) (string, error) {
			return fmt.Sprintf("вход для %s не нужен: токен выдаёт команда на хосте при каждом старте сессии (%s). В Keychain ничего не сохраняется.",
				secret, strings.Join(p.Command, " ")), nil
		},
		Keyless: true,
	},
	// Codex with a ChatGPT subscription: the refresh token stays on the host.
	"chatgpt-oauth": {
		Session: func(store Store, secret string, _ Params, now time.Time) (string, []string, error) {
			return codex.Session(store, secret, nil, now)
		},
		Login: func(store Store, secret string, _ Params, args []string) (string, error) {
			if len(args) > 1 {
				return "", errors.New("лишние аргументы")
			}
			path := ""
			if len(args) == 1 {
				path = args[0]
			}
			if _, err := codex.Import(store, secret, path); err != nil {
				return "", err
			}
			return `вход Codex сохранён в Keychain, дальше токены обновляет box.
  Удалите ~/.codex/auth.json (не через codex logout — он отзовёт токен): refresh-токен
  одноразовый, и Codex на хосте и box будут мешать друг другу.`, nil
		},
		Expiry: func(store Store, secret string) (time.Time, error) {
			return codex.AccessExpiry(store, secret)
		},
		Found: func() bool {
			home, _ := os.UserHomeDir()
			_, err := os.Stat(filepath.Join(home, ".codex", "auth.json"))
			return err == nil
		},
		Usage: "[путь к auth.json]   (по умолчанию ~/.codex/auth.json)",
		VMEnv: []string{codex.IDTokenEnv, codex.AccountIDEnv},
	},
}

// Get returns the driver of a scheme.
func Get(name string) (Driver, error) {
	d, ok := drivers[name]
	if !ok {
		return Driver{}, fmt.Errorf("нет схемы авторизации %q (есть: %v)", name, Names())
	}
	return d, nil
}

// Names lists the known schemes.
func Names() []string {
	out := make([]string, 0, len(drivers))
	for n := range drivers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
