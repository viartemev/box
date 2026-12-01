package keychain

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

type call struct {
	stdin string
	args  []string
}

// fakeTool replaces secret-tool with an in-memory store that answers the way
// libsecret-tools 0.21 does: a missing item is exit code 1 with empty stderr.
func fakeTool(t *testing.T) (map[string]string, *[]call) {
	t.Helper()
	store := map[string]string{}
	var calls []call
	orig := run
	t.Cleanup(func() { run = orig })
	run = func(stdin string, args ...string) ([]byte, string, int, error) {
		calls = append(calls, call{stdin, args})
		key := strings.Join(args[len(args)-4:], " ")
		switch args[0] {
		case "store":
			store[key] = stdin
			return nil, "", 0, nil
		case "lookup":
			v, ok := store[key]
			if !ok {
				return nil, "", 1, nil
			}
			return []byte(v), "", 0, nil
		case "search":
			// Reached only after lookup found nothing, so there is nothing to list.
			return nil, "", 0, nil
		case "clear":
			if _, ok := store[key]; !ok {
				return nil, "", 1, nil
			}
			delete(store, key)
			return nil, "", 0, nil
		}
		t.Fatalf("неожиданный вызов secret-tool %v", args)
		return nil, "", 0, nil
	}
	return store, &calls
}

func TestSecretToolRoundTrip(t *testing.T) {
	store, calls := fakeTool(t)
	if _, err := Get("gitlab"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("до записи: %v", err)
	}
	if ok, err := Exists("gitlab"); err != nil || ok {
		t.Fatalf("Exists до записи: %v, %v", ok, err)
	}
	if err := Set("gitlab", "glpat-secret\n"); err != nil {
		t.Fatal(err)
	}
	// The value is kept byte for byte, trailing newline included.
	if v, err := Get("gitlab"); err != nil || v != "glpat-secret\n" {
		t.Fatalf("Get = %q, %v", v, err)
	}
	if ok, err := Exists("gitlab"); err != nil || !ok {
		t.Fatalf("Exists после записи: %v, %v", ok, err)
	}
	if err := Delete("gitlab"); err != nil {
		t.Fatal(err)
	}
	if err := Available(); err != nil {
		t.Fatal(err)
	}
	if len(store) != 0 {
		t.Errorf("после проверки остались записи: %v", store)
	}
	if err := Delete("gitlab"); err != nil {
		t.Errorf("удаление отсутствующего: %v", err)
	}
	// The secret never reaches argv: everyone on the machine sees it in ps.
	for _, c := range *calls {
		for _, a := range c.args {
			if strings.Contains(a, "glpat-secret") {
				t.Errorf("секрет в аргументах secret-tool: %v", c.args)
			}
		}
	}
	want := []string{"store", "--label=box gitlab", "service", "box", "account", "gitlab"}
	if i := slices.IndexFunc(*calls, func(c call) bool { return c.args[0] == "store" }); i < 0 || !slices.Equal((*calls)[i].args, want) || (*calls)[i].stdin != "glpat-secret\n" {
		t.Errorf("store: %+v", *calls)
	}
}

func TestSecretToolErrors(t *testing.T) {
	orig := run
	t.Cleanup(func() { run = orig })
	for name, tc := range map[string]struct {
		stderr string
		code   int
		err    error
		want   string
	}{
		"нет secret-tool": {err: &exec.Error{Name: "secret-tool", Err: exec.ErrNotFound}, want: "libsecret-tools"},
		// What secret-tool prints over ssh on a server without a desktop session.
		"нет D-Bus": {stderr: "secret-tool: Cannot autolaunch D-Bus without X11 $DISPLAY\n", code: 1, want: "D-Bus сессия"},
		// gnome-keyring started by D-Bus in a session without a desktop login.
		"нет связки ключей": {stderr: "secret-tool: Object does not exist at path “/org/freedesktop/secrets/collection/login”\n", code: 1, want: "gnome-keyring-daemon --replace --unlock"},
		"другой сбой":       {stderr: "secret-tool: No such secret collection at path: /\n", code: 1, want: "No such secret collection"},
		"без stderr":        {code: 2, want: "код выхода 2"},
	} {
		run = func(string, ...string) ([]byte, string, int, error) { return nil, tc.stderr, tc.code, tc.err }
		for op, f := range map[string]func() error{
			"Set":       func() error { return Set("gitlab", "v") },
			"Get":       func() error { _, err := Get("gitlab"); return err },
			"Exists":    func() error { _, err := Exists("gitlab"); return err },
			"Delete":    func() error { return Delete("gitlab") },
			"Available": Available,
		} {
			err := f()
			if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s, %s: %v, ожидалось %q", name, op, err, tc.want)
			}
		}
	}
}

// A locked keyring: lookup finds nothing, search lists the item without its
// secret (output of libsecret-tools 0.21 with gnome-keyring 48).
func TestSecretToolLockedIsNotMissing(t *testing.T) {
	orig := run
	t.Cleanup(func() { run = orig })
	run = func(_ string, args ...string) ([]byte, string, int, error) {
		if args[0] == "search" {
			return []byte("[/3]\nlabel = \nschema = org.freedesktop.Secret.Generic\n"), "secret-tool: Cannot get secret of a locked object\n", 0, nil
		}
		return nil, "", 1, nil
	}
	if _, err := Get("gitlab"); err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "заблокирована") {
		t.Errorf("Get: %v", err)
	}
	if ok, err := Exists("gitlab"); err == nil {
		t.Errorf("Exists: %v, ожидалась ошибка", ok)
	}
}

// Talks to a real Secret Service, so it runs only on request, inside a D-Bus
// session with an unlocked keyring, for example:
//
//	dbus-run-session -- sh -c 'echo -n pw | gnome-keyring-daemon --unlock >/dev/null; BOX_KEYCHAIN_TEST=1 go test ./internal/keychain'
func TestSecretToolLive(t *testing.T) {
	if os.Getenv("BOX_KEYCHAIN_TEST") == "" {
		t.Skip("BOX_KEYCHAIN_TEST не задан")
	}
	if err := Available(); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("box-test-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = Delete(name) })
	if ok, err := Exists(name); err != nil || ok {
		t.Fatalf("до записи: %v, %v", ok, err)
	}
	for _, v := range []string{"one", "two words\n", "three"} {
		if err := Set(name, v); err != nil {
			t.Fatalf("Set(%q): %v", v, err)
		}
		if got, err := Get(name); err != nil || got != v {
			t.Fatalf("Get после Set(%q) = %q, %v", v, got, err)
		}
	}
	if ok, err := Exists(name); err != nil || !ok {
		t.Fatalf("после записи: %v, %v", ok, err)
	}
	if err := Delete(name); err != nil {
		t.Fatal(err)
	}
	if _, err := Get(name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("после удаления: %v", err)
	}
}
