package sandbox

import (
	"slices"
	"strings"
	"testing"
	"time"

	"box/internal/keychain"
)

func TestTaskEnv(t *testing.T) {
	cfg := testConfig(t)
	p, err := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/sub/p", Issue: 12, Branch: "agent/fix-12", Timeout: 40 * time.Minute}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"BOX_REPO":           "g/sub/p",
		"BOX_ISSUE":          "12",
		"BOX_BRANCH":         "agent/fix-12",
		"BOX_FORK_NAMESPACE": "agents",
		"BOX_AGENT_TIMEOUT":  "2100", // 40m minus 5m for commit, push and MR
	} {
		if got, ok := envOf(p.Args, name); !ok || got != want {
			t.Errorf("%s=%q, ждали %q", name, got, want)
		}
	}
	for _, name := range []string{"BOX_PROMPT", "BOX_MR", "BOX_JIRA", "BOX_PUSH_TO_PROJECT"} {
		if v, ok := envOf(p.Args, name); ok {
			t.Errorf("лишняя переменная %s=%q", name, v)
		}
	}
	if !hasPair(p.Args, "--max-duration", "2400s") {
		t.Error("нет --max-duration для --timeout")
	}
	if !hasPair(p.Args, "--label", RepoLabel+"=g/sub/p") {
		t.Error("нет метки с репо для box ps")
	}
	// The prompt is built in the VM: the agent command keeps "{prompt}" for box-task.
	if i := slices.Index(p.Args, "box-task"); i < 0 || !slices.Equal(p.Args[i+1:], cfg.Agents["claude"].TaskCommand) {
		t.Errorf("команда агента: %v", p.Args)
	}
	// msb flags go before the image.
	if slices.Index(p.Args, "--max-duration") > slices.Index(p.Args, cfg.Agents["claude"].Image) {
		t.Error("--max-duration после образа")
	}

	cfg.Task.PushToProject = true
	p, err = Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", MR: 5, Prompt: "и README"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := envOf(p.Args, "BOX_MR"); v != "5" {
		t.Errorf("BOX_MR=%q", v)
	}
	if v, _ := envOf(p.Args, "BOX_PROMPT"); v != "и README" {
		t.Errorf("BOX_PROMPT=%q", v)
	}
	if v, _ := envOf(p.Args, "BOX_PUSH_TO_PROJECT"); v != "1" {
		t.Errorf("BOX_PUSH_TO_PROJECT=%q", v)
	}
	if slices.Contains(p.Args, "--max-duration") {
		t.Error("--max-duration без --timeout")
	}
}

func TestTaskFromJira(t *testing.T) {
	cfg := testConfig(t)
	p, err := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Jira: "SHOP-42"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"BOX_JIRA":        "SHOP-42",
		"BOX_JIRA_HOST":   "jira.example.corp",
		"BOX_JIRA_ENV":    "JIRA_TOKEN",
		"BOX_JIRA_HEADER": "Authorization",
		"BOX_JIRA_SCHEME": "Bearer",
	} {
		if got, _ := envOf(p.Args, name); got != want {
			t.Errorf("%s=%q, ждали %q", name, got, want)
		}
	}
	if v, ok := envOf(p.Args, "BOX_JIRA_USER"); ok {
		t.Errorf("BOX_JIRA_USER=%q без user", v)
	}

	// Without the Jira token the task would start with nothing to do.
	noJira := func(name string) (string, error) {
		if name == "jira" {
			return "", keychain.ErrNotFound
		}
		return fakeSecrets(name)
	}
	if _, err := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Jira: "SHOP-42"}, noJira); err == nil || !strings.Contains(err.Error(), "box login jira") {
		t.Errorf("--jira без токена: %v", err)
	}
	// Without --jira a missing Jira token is fine, as before.
	if _, err := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "x"}, noJira); err != nil {
		t.Errorf("задача без --jira и без токена Jira: %v", err)
	}

	// Basic with a login: box-task gets the login and builds base64(user:$JIRA_TOKEN)
	// itself, not a header prefix to glue the placeholder to.
	svc := cfg.Services["jira"]
	svc.User = "robot"
	cfg.Services["jira"] = svc
	if p, err = Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Jira: "SHOP-42"}, fakeSecrets); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"BOX_JIRA_ENV": "JIRA_TOKEN", "BOX_JIRA_HEADER": "Authorization", "BOX_JIRA_USER": "robot"} {
		if got, _ := envOf(p.Args, name); got != want {
			t.Errorf("Basic: %s=%q, ждали %q", name, got, want)
		}
	}
	for _, name := range []string{"BOX_JIRA_SCHEME", "BOX_JIRA_AUTH"} {
		if v, ok := envOf(p.Args, name); ok {
			t.Errorf("Basic: лишняя %s=%q", name, v)
		}
	}
	svc.User = ""
	cfg.Services["jira"] = svc

	// Jira added to the session by a project profile, not by the mode.
	svc.Modes = []string{"box"}
	cfg.Services["jira"] = svc
	s := Session{Mode: "task", Agent: "claude", Repo: "g/p", Jira: "SHOP-42"}
	if err := CheckTask(cfg, s); err == nil {
		t.Error("--jira без Jira в режиме и профиле: ожидался отказ")
	}
	s.Services = []string{"jira"}
	p, err = Build(cfg, s, fakeSecrets)
	if err != nil {
		t.Fatalf("Jira из профиля проекта: %v", err)
	}
	if got, _ := envOf(p.Args, "BOX_JIRA_HOST"); got != "jira.example.corp" {
		t.Errorf("Jira из профиля проекта: BOX_JIRA_HOST=%q", got)
	}

	// No service of kind jira in the session: refused before the VM.
	svc = cfg.Services["jira"]
	svc.Kind = ""
	cfg.Services["jira"] = svc
	if err := CheckTask(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Jira: "SHOP-42"}); err == nil || !strings.Contains(err.Error(), "нет сервиса Jira") {
		t.Errorf("--jira без сервиса: %v", err)
	}
}

func TestCheckTaskOptions(t *testing.T) {
	base := Session{Mode: "task", Agent: "claude", Repo: "g/p"}
	with := func(f func(*Session)) Session { s := base; f(&s); return s }
	for _, tc := range []struct {
		name string
		s    Session
		want string // "" — no error
	}{
		{"text", with(func(s *Session) { s.Prompt = "x" }), ""},
		{"issue", with(func(s *Session) { s.Issue = 3 }), ""},
		{"mr", with(func(s *Session) { s.MR = 3 }), ""},
		{"jira", with(func(s *Session) { s.Jira = "AB_1-12" }), ""},
		{"nothing", base, "нет задачи"},
		{"issue and mr", with(func(s *Session) { s.Issue, s.MR = 1, 2 }), "что-то одно"},
		{"issue and jira", with(func(s *Session) { s.Issue, s.Jira = 1, "A-1" }), "что-то одно"},
		{"negative", with(func(s *Session) { s.Issue = -1 }), "больше 0"},
		{"jira key", with(func(s *Session) { s.Jira = "shop-1" }), "PROJ-123"},
		{"jira key path", with(func(s *Session) { s.Jira = "A-1/../x" }), "PROJ-123"},
		{"branch", with(func(s *Session) { s.Prompt, s.Branch = "x", "agent/fix-1" }), ""},
		{"branch bad", with(func(s *Session) { s.Prompt, s.Branch = "x", "a..b" }), "check-ref-format"},
		{"branch option", with(func(s *Session) { s.Prompt, s.Branch = "x", "-f" }), "недопустимое"},
		{"branch with mr", with(func(s *Session) { s.MR, s.Branch = 1, "x" }), "--branch не нужен"},
		{"timeout", with(func(s *Session) { s.Prompt, s.Timeout = "x", 30*time.Minute }), ""},
		{"timeout short", with(func(s *Session) { s.Prompt, s.Timeout = "x", 30*time.Second }), "--timeout"},
		{"repo one segment", with(func(s *Session) { s.Prompt, s.Repo = "x", "project" }), "--repo"},
		{"repo url", with(func(s *Session) { s.Prompt, s.Repo = "x", "https://gitlab/g/p" }), "--repo"},
		{"repo option", with(func(s *Session) { s.Prompt, s.Repo = "x", "-g/p" }), "--repo"},
		{"repo dots", with(func(s *Session) { s.Prompt, s.Repo = "x", "g/../p" }), "--repo"},
	} {
		err := CheckTaskOptions(tc.s)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: ждали ошибку с %q, получено %v", tc.name, tc.want, err)
		}
	}
}

func TestAgentTimeout(t *testing.T) {
	for total, want := range map[time.Duration]time.Duration{
		2 * time.Minute:  90 * time.Second, // a quarter is kept for commit and push
		10 * time.Minute: 7*time.Minute + 30*time.Second,
		time.Hour:        55 * time.Minute, // at most 5 minutes
	} {
		if got := AgentTimeout(total); got != want {
			t.Errorf("AgentTimeout(%s) = %s, ждали %s", total, got, want)
		}
	}
}
