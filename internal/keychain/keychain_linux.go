// Package keychain stores box secrets. On Linux they go to the Secret Service
// of the desktop session (gnome-keyring, KeePassXC and the like) through
// secret-tool(1) from libsecret, as items with attributes service=box and
// account=<name>.
//
// This is weaker than the macOS keychain. The Secret Service has no access list
// per program: while the keyring is unlocked, any process of the user reads a
// box token with `secret-tool lookup service box account gitlab`, without a
// prompt. On macOS the token is open to the user's processes only through the
// environment of a running msb (ps -E); here it is open all the time, sandbox
// or not. Short-lived tokens of the agent account with minimal rights are what
// keeps that acceptable, as on macOS.
//
// The value always travels through stdin and stdout, never through argv, where
// every user on the machine would see it in ps.
package keychain

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

const storeName = "Secret Service (libsecret)"

// run executes secret-tool with stdin and returns its stdout, stderr and exit
// code; err is set only when the program could not run at all. Tests replace it.
var run = func(stdin string, args ...string) (stdout []byte, stderr string, code int, err error) {
	cmd := exec.Command("secret-tool", args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.Bytes(), errb.String(), ee.ExitCode(), nil
	}
	return out.Bytes(), errb.String(), 0, err
}

// service is the Secret Service attribute every box secret is under.
const service = "box"

func attrs(name string) []string { return []string{"service", service, "account", name} }

// toolErr explains a failed secret-tool call. secret-tool reports a missing
// item as exit code 1 with nothing on stderr, so callers check for that first.
func toolErr(op, name string, stderr string, code int, err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("keychain: нет secret-tool. Поставьте libsecret-tools (Debian, Ubuntu) или libsecret (Fedora) и Secret Service, например gnome-keyring")
	}
	if err != nil {
		return fmt.Errorf("keychain: %s %s: %v", op, name, err)
	}
	msg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(stderr), "secret-tool:"))
	if msg == "" {
		msg = fmt.Sprintf("код выхода %d", code)
	}
	// secret-tool talks to the Secret Service over the D-Bus session bus. A
	// server without a desktop session may have neither, and the error says
	// only that D-Bus could not be started. With the bus but without a desktop
	// login, nothing creates or unlocks the default keyring, and gnome-keyring
	// answers that the collection does not exist or is locked.
	switch {
	case strings.Contains(msg, "D-Bus") || strings.Contains(msg, "org.freedesktop.secrets"):
		msg += ". Нужна D-Bus сессия пользователя и Secret Service (gnome-keyring, KeePassXC): на сервере без GUI их нет, см. раздел Linux в README"
	case strings.Contains(msg, "/collection/") || strings.Contains(msg, "locked"):
		msg += ". Связки ключей нет или она заблокирована: на сервере без GUI её создаёт и открывает gnome-keyring-daemon --replace --unlock, см. раздел Linux в README"
	}
	return fmt.Errorf("keychain: %s %s: %s", op, name, msg)
}

func notFound(stderr string, code int, err error) bool {
	return err == nil && code == 1 && strings.TrimSpace(stderr) == ""
}

func Set(name, value string) error {
	// store replaces an item with the same attributes, so a failed write leaves
	// the previous value.
	_, stderr, code, err := run(value, append([]string{"store", "--label=box " + name}, attrs(name)...)...)
	if err != nil || code != 0 {
		return toolErr("запись", name, stderr, code, err)
	}
	return nil
}

func Get(name string) (string, error) {
	out, stderr, code, err := run("", append([]string{"lookup"}, attrs(name)...)...)
	if notFound(stderr, code, err) {
		if lockedItem(name) {
			return "", fmt.Errorf("keychain: чтение %s: связка ключей заблокирована. На сервере без GUI её открывает gnome-keyring-daemon --replace --unlock, см. раздел Linux в README", name)
		}
		return "", fmt.Errorf("%s: %w (box login %s)", name, ErrNotFound, name)
	}
	if err != nil || code != 0 {
		return "", toolErr("чтение", name, stderr, code, err)
	}
	// secret-tool adds a newline only when stdout is a terminal; here it is a pipe.
	return string(out), nil
}

// lockedItem tells a locked item from a missing one: lookup answers the same
// for both, and box would ask for a login the user has already done. search
// still lists a locked item, only without its secret.
func lockedItem(name string) bool {
	out, _, code, err := run("", append([]string{"search"}, attrs(name)...)...)
	return err == nil && code == 0 && len(bytes.TrimSpace(out)) > 0
}

// Exists reports whether the secret is stored. `secret-tool search` would not
// read less: it prints the secret along with the attributes. So this is a
// lookup whose value is dropped at once.
func Exists(name string) (bool, error) {
	_, err := Get(name)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrNotFound):
		return false, nil
	default:
		return false, err
	}
}

func Delete(name string) error {
	_, stderr, code, err := run("", append([]string{"clear"}, attrs(name)...)...)
	if notFound(stderr, code, err) || (err == nil && code == 0) {
		return nil
	}
	return toolErr("удаление", name, stderr, code, err)
}

// Available reports whether secrets can be stored: secret-tool is installed,
// reaches a Secret Service, and the default keyring takes a write. A lookup
// alone is not enough: without a login keyring, or with a locked one, reads
// find nothing and only writes fail. The probe item is removed right away.
func Available() error {
	const probe = "box-doctor-probe"
	if err := Set(probe, "probe"); err != nil {
		return err
	}
	return Delete(probe)
}
