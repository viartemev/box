package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"box/internal/config"
	"box/internal/sandbox"
)

var errPrepared = errors.New("prepare вызван")

// stubPrepare replaces prepare, which touches DNS, Keychain, GitLab and images,
// and reports whether a session got that far.
func stubPrepare(t *testing.T) *bool {
	called := false
	old := prepareSession
	prepareSession = func(*config.Config, *sandbox.Session) (sandbox.Secrets, error) {
		called = true
		return nil, errPrepared
	}
	oldInteractive := prepareInteractiveSession
	prepareInteractiveSession = func(*config.Config, string) error {
		called = true
		return errPrepared
	}
	t.Cleanup(func() {
		prepareSession = old
		prepareInteractiveSession = oldInteractive
	})
	return &called
}

// A forgotten --repo must be reported at once, not after box has refreshed
// DNS, rotated the GitLab token, asked for a login and built the image.
func TestBadArgumentsFailBeforePrepare(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		fork bool // task.fork_namespace in box.yaml
		want string
	}{
		{"task без --repo", []string{"task", "--agent", "claude", "почини тест"}, true, "--repo"},
		{"task без задачи", []string{"task", "--agent", "claude", "--repo", "g/p"}, true, "нет задачи"},
		{"task без fork_namespace", []string{"task", "--agent", "claude", "--repo", "g/p", "почини тест"}, false, "fork_namespace"},
		{"нет агента", []string{"task", "--agent", "nope", "--repo", "g/p", "почини тест"}, true, "нет агента"},
		{"нет агента в box", []string{"--agent", "nope", "."}, true, "нет агента"},
		{"домашняя папка", []string{"--untrusted", "--agent", "claude", "~"}, true, "домашняя"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if tc.fork {
				os.MkdirAll(config.Dir(), 0o755)
				os.WriteFile(filepath.Join(config.Dir(), "box.yaml"), []byte("task:\n  fork_namespace: agents\n"), 0o644)
			}
			for i, a := range tc.args {
				if a == "~" {
					tc.args[i] = home
				}
			}
			called := stubPrepare(t)
			err := run(tc.args)
			if *called {
				t.Fatal("prepare вызван до проверки аргументов")
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ожидали ошибку с %q, получили %v", tc.want, err)
			}
		})
	}
}

// The stub is wired in: valid arguments get to prepare.
func TestGoodArgumentsReachPrepare(t *testing.T) {
	for _, args := range [][]string{
		{"task", "--agent", "claude", "--repo", "g/p", "почини", "тест"},
		{"--untrusted", "--agent", "claude", "."},
		{"exec", "--agent", "claude"},
	} {
		t.Setenv("HOME", t.TempDir())
		os.MkdirAll(config.Dir(), 0o755)
		os.WriteFile(filepath.Join(config.Dir(), "box.yaml"), []byte("task:\n  fork_namespace: agents\n"), 0o644)
		called := stubPrepare(t)
		if err := run(args); !errors.Is(err, errPrepared) || !*called {
			t.Errorf("%v: ожидали вызов prepare, получили %v", args, err)
		}
	}
}

// --dry-run shows the session and stops before prepare: no token, no VM.
func TestDryRunStopsBeforePrepare(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	called := stubPrepare(t)
	for _, args := range [][]string{
		{"--dry-run", "--agent", "claude", t.TempDir()},
		{"ask", "--dry-run", "--agent", "claude", "как дела?"},
		{"--untrusted", "--dry-run", "--agent", "claude", "."},
	} {
		if err := run(args); err != nil || *called {
			t.Errorf("%v: %v, prepare вызван: %v", args, err, *called)
		}
	}
	cfg := testConfig(t)
	var out strings.Builder
	s := sandbox.Session{Mode: "ask", Agent: "claude", Workdir: t.TempDir()}
	if err := dryRun(&out, cfg, s, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"режим:     ask", "(только чтение)", "anthropic", "LLM агента"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("нет %q:\n%s", want, out.String())
		}
	}
}
