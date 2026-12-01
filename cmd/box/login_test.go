package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"box/internal/config"
)

func TestReadToken(t *testing.T) {
	for in, want := range map[string]string{
		"tok\n":          "tok",
		"tok":            "tok", // pipe without a newline
		"  tok \r\nrest": "tok",
		"tok\nsecond\n":  "tok",
	} {
		got, err := readToken(t, in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "\n", "   \n"} {
		if _, err := readToken(t, in); err == nil {
			t.Errorf("%q: ожидалась ошибка «пустой токен»", in)
		}
	}
}

// A terminal never closes stdin after Enter: the token must come back anyway.
func TestReadTokenDoesNotWaitForEOF(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write([]byte("secret\n")) // and the pipe stays open
	done := make(chan string, 1)
	go func() { v, _ := readLine(pr); done <- v }()
	select {
	case v := <-done:
		if v != "secret\n" {
			t.Fatalf("got %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("readToken ждёт EOF после Enter")
	}
}

// readToken is box login reading from a terminal: the first line, trimmed.
func readToken(t *testing.T, in string) (string, error) {
	t.Helper()
	line, err := readLine(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	return tokenFrom("", line)
}

// claudePattern is the built-in token_pattern of the Claude subscription secret.
func claudePattern(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, svc := range servicesOfSecret(cfg, "claude") {
		if svc.TokenPattern != "" {
			return svc.TokenPattern
		}
	}
	t.Fatal("у секрета claude нет token_pattern")
	return ""
}

func TestTokenFromClaude(t *testing.T) {
	pattern := claudePattern(t)
	const tok = "sk-ant-oat01-AbCdEf0123456789_-AbCdEf0123456789"
	for name, in := range map[string]string{
		"plain":            tok + "\n",
		"escape codes":     "\x1b[?2004h\x1b[?25l\x1b[2K\rOpen the browser… \x1b[0m\n" + tok + "\x1b[?2004l\n",
		"surrounded":       "Your token:\n\n  " + tok + "  \nStore it safely\n",
		"no trailing line": tok,
	} {
		if got, err := tokenFrom(pattern, in); err != nil || got != tok {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
	// What `claude setup-token | box login claude` really stored before: only terminal noise.
	if _, err := tokenFrom(pattern, "\x1b[?2004h\x1b[?25l"); err == nil {
		t.Error("мусор без токена принят за токен")
	}
	if _, err := tokenFrom(pattern, ""); err == nil {
		t.Error("пустой ввод принят")
	}
}

func TestTokenFromOthersKeepsFirstLine(t *testing.T) {
	if got, err := tokenFrom("", "\n\x1b[0mglpat-xyz\nignored\n"); err != nil || got != "glpat-xyz" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestTypoIsNotAFolderOrASecret(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := run([]string{"sevice", "list"}); err == nil || !strings.Contains(err.Error(), "не команда box") {
		t.Errorf("box sevice list: %v", err)
	}
	// Without a profile there is no GitLab to suggest, only the profile itself.
	if err := run([]string{"login", "gitlab"}); err == nil || !strings.Contains(err.Error(), "ставит профиль") {
		t.Errorf("box login gitlab без профиля: %v", err)
	}
	installRepoProfile(t)
	if err := run([]string{"login", "gilab"}); err == nil || !strings.Contains(err.Error(), "gitlab") || strings.Contains(err.Error(), "ставит профиль") {
		t.Errorf("box login gilab: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gitlab", "github", "claude", "codex"} {
		if len(servicesOfSecret(cfg, name)) == 0 {
			t.Errorf("%s: нет сервиса с этим секретом", name)
		}
	}
}

// installRepoProfile puts the profile shipped with box in place, as install.sh does.
func installRepoProfile(t *testing.T) {
	t.Helper()
	data, err := devProfile()
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755)
	if err := os.WriteFile(config.ProfilePath(), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// box login is how a broken config gets fixed, so a config error only warns:
// here login gets past it and stops at the empty token, before the Keychain.
func TestLoginWorksWithBrokenConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "box")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "box.yaml"), []byte("services:\n  gitlab:\n    header: [PRIVATE-TOKEN]\n"), 0o644)
	if _, err := config.Load(); err == nil {
		t.Fatal("конфиг с опечаткой загрузился")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	stdin := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = stdin; r.Close() }()
	if err := login([]string{"gitlab"}); err == nil || !strings.Contains(err.Error(), "пустой токен") {
		t.Errorf("ожидалась ошибка про пустой токен, получено: %v", err)
	}
}
