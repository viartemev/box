package auth

import (
	"strings"
	"testing"
	"time"
)

func TestCommandDriverRunsCommand(t *testing.T) {
	d, err := Get(Command)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Keyless {
		t.Error("command должен быть без Keychain")
	}
	// The store is never touched: a nil one would panic.
	v, env, err := d.Session(nil, "gcp", Params{Command: []string{"sh", "-c", "echo '  tok-123  '"}}, time.Now())
	if err != nil || v != "tok-123" || len(env) != 0 {
		t.Errorf("got %q %v %v", v, env, err)
	}
	msg, err := d.Login(nil, "gcp", Params{Command: []string{"gcloud", "auth", "print-access-token"}}, nil)
	if err != nil || !strings.Contains(msg, "не нужен") || !strings.Contains(msg, "gcloud auth print-access-token") {
		t.Errorf("login: %q %v", msg, err)
	}
}

func TestTokenCommandRejectsBadOutput(t *testing.T) {
	cases := map[string]struct {
		argv []string
		want string
	}{
		"пустой вывод":    {[]string{"sh", "-c", "echo '   '; echo 'not logged in' >&2"}, "ничего не вывел:\n  not logged in"},
		"несколько строк": {[]string{"sh", "-c", "printf 'SECRETVAL\\nb\\n'"}, "несколько строк"},
		"код выхода":      {[]string{"sh", "-c", "echo SECRETVAL; echo 'token expired' >&2; exit 3"}, "token expired"},
		"нет команды":     {[]string{"box-no-such-command-xyz"}, "нет команды box-no-such-command-xyz"},
		"пустая команда":  {nil, "token_command пуст"},
		"слишком длинный": {[]string{"sh", "-c", "head -c 70000 /dev/zero | tr '\\0' a"}, "слишком много"},
		"stdin не ждётся": {[]string{"sh", "-c", "read x; echo \"got:$x\""}, ""},
	}
	for what, c := range cases {
		v, err := runTokenCommand(c.argv)
		if c.want == "" {
			if err != nil || v != "got:" {
				t.Errorf("%s: %q %v", what, v, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено %q %v", what, c.want, v, err)
		}
		// The output is the token: it must never end up in a message.
		if err != nil && strings.Contains(err.Error(), "SECRETVAL") {
			t.Errorf("%s: вывод команды в ошибке: %v", what, err)
		}
	}
}

func TestTokenCommandTimeout(t *testing.T) {
	old := CommandTimeout
	CommandTimeout = 200 * time.Millisecond
	t.Cleanup(func() { CommandTimeout = old })
	start := time.Now()
	// A child that keeps stdout open must not hold box past the timeout either.
	_, err := runTokenCommand([]string{"sh", "-c", "echo waiting for login >&2; sleep 5 & sleep 5"})
	if err == nil || !strings.Contains(err.Error(), "не ответил за") || !strings.Contains(err.Error(), "waiting for login") {
		t.Errorf("ошибка: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("таймаут не сработал: %v", d)
	}
}
