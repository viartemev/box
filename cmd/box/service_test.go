package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"box/internal/config"
)

var testModes = map[string]bool{"untrusted": true, "box": true, "task": true, "machine": true}

func TestNewServiceDefaults(t *testing.T) {
	svc, err := newService("sonar", config.Service{Host: "Sonar.Example.corp", DNS: "corp", Description: "SonarQube"}, false, map[string]bool{}, testModes)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Env != "SONAR_TOKEN" || svc.Secret != "sonar" || svc.Host != "sonar.example.corp" ||
		len(svc.Headers) != 1 || svc.Headers[0] != "Authorization" || strings.Join(svc.Modes, ",") != "box,task,machine" {
		t.Errorf("%+v", svc)
	}
}

func TestNewServiceModeNone(t *testing.T) {
	svc, err := newService("openai", config.Service{Host: "api.openai.com", Description: "LLM", Modes: []string{"none"}}, false, map[string]bool{}, map[string]bool{"box": true})
	if err != nil || len(svc.Modes) != 0 {
		t.Errorf("--mode none: %+v %v", svc.Modes, err)
	}
}

func TestNewServiceRejects(t *testing.T) {
	ok := config.Service{Host: "x.example.corp", Description: "d"}
	cases := map[string]struct {
		name string
		mut  func(*config.Service)
	}{
		"имя с заглавными":    {"Sonar", func(*config.Service) {}},
		"имя занято":          {"jira", func(*config.Service) {}},
		"хост со схемой":      {"a-svc", func(s *config.Service) { s.Host = "https://x.example.corp" }},
		"хост с путём":        {"a-svc", func(s *config.Service) { s.Host = "x.example.corp/api" }},
		"хост без точки":      {"a-svc", func(s *config.Service) { s.Host = "localhost" }},
		"эхо-сервис":          {"a-svc", func(s *config.Service) { s.Host = "httpbin.org" }},
		"эхо-поддомен":        {"a-svc", func(s *config.Service) { s.Host = "my.webhook.site" }},
		"без описания":        {"a-svc", func(s *config.Service) { s.Description = " " }},
		"плохой dns":          {"a-svc", func(s *config.Service) { s.DNS = "lan" }},
		"env строчными":       {"a-svc", func(s *config.Service) { s.Env = "my_token" }},
		"env с пробелом":      {"a-svc", func(s *config.Service) { s.Env = "A B" }},
		"заголовок с ':'":     {"a-svc", func(s *config.Service) { s.Headers = []string{"X: y"} }},
		"scheme с пробелом":   {"a-svc", func(s *config.Service) { s.Scheme = "Bearer x" }},
		"неизвестный режим":   {"a-svc", func(s *config.Service) { s.Modes = []string{"nope"} }},
		"env с BOX_":          {"a-svc", func(s *config.Service) { s.Env = "BOX_SERVICES" }},
		"env с MSB_":          {"a-svc", func(s *config.Service) { s.Env = "MSB_X" }},
		"описание в 2 строки": {"a-svc", func(s *config.Service) { s.Description = "d\n<!-- box:services:end -->" }},
		"описание с <!--":     {"a-svc", func(s *config.Service) { s.Description = "d <!-- x" }},
		"also с IP":           {"a-svc", func(s *config.Service) { s.Also = []string{"10.0.0.1"} }},
		"also — эхо-сервис":   {"a-svc", func(s *config.Service) { s.Also = []string{"httpbin.org"} }},
		"also — маска":        {"a-svc", func(s *config.Service) { s.Also = []string{"*.example.corp"} }},
	}
	for what, c := range cases {
		svc := ok
		c.mut(&svc)
		if _, err := newService(c.name, svc, false, map[string]bool{"jira": true}, testModes); err == nil {
			t.Errorf("%s: ожидалась ошибка", what)
		}
	}
}

// The secret of a new service is named after it: names of existing secrets
// (claude, codex) must be taken, or the new host would get their tokens.
func TestTakenNamesIncludeSecrets(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	taken := takenNames(cfg)
	for _, name := range []string{"anthropic", "claude", "codex"} {
		if !taken[name] {
			t.Errorf("имя %s не занято", name)
		}
		if _, err := newService(name, config.Service{Host: "x.example.org", Description: "d"}, false, taken, testModes); err == nil {
			t.Errorf("%s: ожидалась ошибка", name)
		}
	}
}

// An invalid result must not reach the disk: a broken config stops every box command.
func TestUpdateServicesRollsBack(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	file := servicesFile()
	sonar := config.Service{Host: "sonar.example.org", DNS: "public", Secret: "sonar", Env: "SONAR_TOKEN",
		Headers: []string{"Authorization"}, Description: "SonarQube"}

	// A new file with an invalid service is not created.
	dup := sonar
	dup.Env = "CLAUDE_CODE_OAUTH_TOKEN"
	if _, err := updateServices(file, func(u userServices) error { u.Services["sonar"] = dup; return nil }); err == nil {
		t.Fatal("ожидалась ошибка про занятую переменную")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("файл с ошибкой остался: %v", err)
	}

	// An existing file stays as it was.
	if _, err := updateServices(file, func(u userServices) error { u.Services["sonar"] = sonar; return nil }); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(file)
	// box.yaml tunes sonar: without the service in box.d it would be left without a host.
	userYAML := "services:\n  sonar:\n    headers: [X-Auth]\n"
	if err := os.WriteFile(filepath.Join(config.Dir(), "box.yaml"), []byte(userYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := updateServices(file, func(u userServices) error { delete(u.Services, "sonar"); return nil }); err == nil {
		t.Fatal("ожидалась ошибка: box.yaml ещё правит sonar")
	}
	if after, _ := os.ReadFile(file); string(after) != string(before) {
		t.Errorf("файл не восстановлен:\n%s", after)
	}
	if _, err := config.Load(); err != nil {
		t.Errorf("конфиг сломан после отката: %v", err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(file), "*.tmp"))
	if len(leftovers) > 0 {
		t.Errorf("временные файлы: %v", leftovers)
	}
}

// The hook is what makes the agent aware of its variables, so it is run for real
// with the same jq the image has.
func TestServicesHookWritesInstructions(t *testing.T) {
	needTools(t, "jq")
	home := t.TempDir()
	// .pi/agent is not created: the hook makes the directory of an instruction file.
	for _, d := range []string{".claude", ".codex"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	existing := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.WriteFile(existing, []byte("# user notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A begin marker without its end (removed by hand) must not swallow the text after it.
	orphan := filepath.Join(home, ".codex", "AGENTS.md")
	if err := os.WriteFile(orphan, []byte("<!-- box:services:begin -->\n# codex notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	services := `[{"name":"jira","host":"jira.example.corp","env":"JIRA_TOKEN","description":"Jira: задачи","use":"Authorization: Bearer $JIRA_TOKEN"},{"name":"bare","host":"b.example.org","env":"BARE_TOKEN"},{"name":"nexus","host":"nexus.example.org","env":"NEXUS_TOKEN","user":"robot","user_env":"NEXUS_TOKEN_USER","use":"Authorization: Basic base64(robot:$NEXUS_TOKEN)"}]`
	run := func() {
		cmd := exec.Command("sh", "../../images/base/box-services.sh")
		cmd.Env = append(os.Environ(), "HOME="+home, "BOX_SERVICES="+services,
			"BOX_TOOLS="+`[{"name":"jira","description":"Jira CLI","services":["jira"]}]`,
			"BOX_MCP="+`[{"name":"jira-mcp","url":"https://jira.example.corp/mcp","transport":"http","service":"jira"}]`,
			"BOX_INSTRUCTIONS=~/.claude/CLAUDE.md:~/.codex/AGENTS.md:~/.pi/agent/AGENTS.md:/etc/evil")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	run()
	run() // a machine restart runs the hook again: the block must be replaced, not doubled
	for _, f := range []string{".claude/CLAUDE.md", ".codex/AGENTS.md", ".pi/agent/AGENTS.md"} {
		data, err := os.ReadFile(filepath.Join(home, f))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for _, want := range []string{"**jira**: Jira: задачи", "https://jira.example.corp", "`$JIRA_TOKEN`", "`Authorization: Bearer $JIRA_TOKEN`", "**bare**: no description", "- `jira`: Jira CLI (services: jira)", "## Environment (box)",
			"## MCP servers in this sandbox (box)", "- **jira-mcp**: https://jira.example.corp/mcp (http, service jira)",
			"login: `robot`, also in `$NEXUS_TOKEN_USER`", "`curl -u \"$NEXUS_TOKEN_USER:$NEXUS_TOKEN\" …`", "`Authorization: Basic base64(robot:$NEXUS_TOKEN)`"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: нет %q", f, want)
			}
		}
		if strings.Count(text, "login:") != 1 {
			t.Errorf("%s: логин не только у nexus:\n%s", f, text)
		}
		if strings.Count(text, "box:services:end") != 1 {
			t.Errorf("%s: блок продублирован:\n%s", f, text)
		}
	}
	if data, _ := os.ReadFile(existing); !strings.Contains(string(data), "# user notes") {
		t.Error("существующие инструкции пользователя затёрты")
	}
	if data, _ := os.ReadFile(orphan); !strings.Contains(string(data), "# codex notes") {
		t.Errorf("текст после begin без end потерян:\n%s", data)
	}
	if _, err := os.Stat(filepath.Join(home, ".box", "services.md")); err != nil {
		t.Error(err)
	}
}

func TestFilesHookWritesAgentFiles(t *testing.T) {
	needTools(t, "jq")
	home := t.TempDir()
	files := `{"~/.pi/agent/models.json":"{\"providers\":{}}\n","~/.x/a b.txt":"line1\nline2","/etc/evil":"x"}`
	cmd := exec.Command("sh", "../../images/base/box-files.sh")
	cmd.Env = append(os.Environ(), "HOME="+home, "BOX_FILES="+files)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for rel, want := range map[string]string{".pi/agent/models.json": "{\"providers\":{}}\n", ".x/a b.txt": "line1\nline2"} {
		data, err := os.ReadFile(filepath.Join(home, rel))
		if err != nil || string(data) != want {
			t.Errorf("%s: %q %v", rel, data, err)
		}
		if fi, _ := os.Stat(filepath.Join(home, rel)); fi == nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: права %v", rel, fi.Mode())
		}
	}
}

// Without services (mode untrusted) the agent still has to learn the environment: read-only
// tree, no tokens, which tools exist. Before, the hook exited and left it guessing.
func TestServicesHookWithoutServicesDescribesEnvironment(t *testing.T) {
	text := runServicesHook(t, "BOX_MODE=untrusted", "BOX_MOUNT=ro")
	for _, want := range []string{"## Environment (box)", "mode `untrusted`", "read-only", "Installed programs:", "None. No host is reachable"} {
		if !strings.Contains(text, want) {
			t.Errorf("нет %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "box:services:begin") != 1 {
		t.Errorf("блок не один:\n%s", text)
	}
}

// The mode text follows BOX_MOUNT, not the name: the user's own mode gets the
// same text as the built-in mode with that mount, under its own name.
func TestServicesHookDescribesModeByMount(t *testing.T) {
	for mount, want := range map[string]string{
		"ro":   "mode `review`: the working directory is mounted read-only",
		"rw":   "mode `review`: the working directory is read-write, but `.git` is read-only",
		"none": "mode `review`: nothing from the host is mounted; the project is cloned inside the VM",
	} {
		if text := runServicesHook(t, "BOX_MODE=review", "BOX_MOUNT="+mount); !strings.Contains(text, want) {
			t.Errorf("mount %s: нет %q:\n%s", mount, want, text)
		}
	}
}

// runServicesHook runs the image hook with a clean BOX_* environment and returns
// the block it wrote into the agent's instruction file.
func runServicesHook(t *testing.T, vars ...string) string {
	t.Helper()
	needTools(t, "jq")
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "../../images/base/box-services.sh")
	env := []string{}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "BOX_") {
			env = append(env, e)
		}
	}
	cmd.Env = append(append(env, "HOME="+home, "BOX_INSTRUCTIONS=~/.claude/CLAUDE.md"), vars...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", "CLAUDE.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestNewServiceWithoutToken(t *testing.T) {
	svc, err := newService("nexus", config.Service{Host: "nexus.example.corp", DNS: "corp", Description: "Nexus", Port: 8443,
		Env: "X", Headers: []string{"Authorization"}}, true, map[string]bool{}, testModes)
	if err != nil {
		t.Fatal(err)
	}
	if svc.Secret != "" || svc.Env != "" || svc.Headers != nil || svc.Port != 8443 {
		t.Errorf("%+v", svc)
	}
	// A token is substituted only on 443.
	if _, err := newService("nexus", config.Service{Host: "nexus.example.corp", Description: "Nexus", Port: 8443}, false, map[string]bool{}, testModes); err == nil {
		t.Error("токен на порту 8443: ожидалась ошибка")
	}
}

func TestServiceAddSetAndExtraArgs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// No resolver in a test HOME: the real check waited half a minute to say so.
	old := ensureDNS
	ensureDNS = func(*config.Config) error { return errors.New("резолвер не установлен") }
	t.Cleanup(func() { ensureDNS = old })
	// Checked before anything is written or the resolver is touched.
	if err := serviceAdd([]string{"sonar", "--host", "sonar.example.org", "--description", "Sonar", "qube"}, false); err == nil || !strings.Contains(err.Error(), "в кавычках") {
		t.Errorf("лишний аргумент: %v", err)
	}
	if err := serviceAdd([]string{"sonar", "--host", "x.example.org"}, true); err == nil || !strings.Contains(err.Error(), "не через box service add") {
		t.Errorf("set несуществующего: %v", err)
	}
	file := servicesFile()
	add := func(svc config.Service) {
		if _, err := updateServices(file, func(u userServices) error { u.Services["sonar"] = svc; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	add(config.Service{Host: "sonar.example.org", DNS: "public", Secret: "sonar", Env: "SONAR_TOKEN",
		Headers: []string{"Authorization"}, Description: "SonarQube", Modes: []string{"box"}})
	if err := serviceAdd([]string{"sonar", "--host", "x.example.org", "--description", "d"}, false); err == nil || !strings.Contains(err.Error(), "box service set") {
		t.Errorf("повторный add: %v", err)
	}
	// The file is written before the resolver is touched: set ends with the
	// resolver's error, and the change is already in the file.
	if err := serviceAdd([]string{"sonar", "--also", "CDN.example.org"}, true); err == nil || !strings.Contains(err.Error(), "DNS-резолвер") {
		t.Errorf("set --also: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if s := cfg.Services["sonar"]; !slices.Equal(s.Also, []string{"cdn.example.org"}) || s.Secret != "sonar" || s.Host != "sonar.example.org" {
		t.Errorf("set --also: %+v", s)
	}
	if s := cfg.Services["sonar"]; !slices.Equal(s.Modes, []string{"box"}) {
		t.Errorf("set без --mode поменял режимы: %v", s.Modes)
	}

	// A service out of every mode (--mode none, box service disable) stays out
	// when set changes something else; --mode brings it back.
	stored := func() config.Service {
		t.Helper()
		var s config.Service
		_, err := updateServices(file, func(u userServices) error { s = u.Services["sonar"]; return errUnchanged })
		if err != nil && !errors.Is(err, errUnchanged) {
			t.Fatal(err)
		}
		return s
	}
	add(config.Service{Host: "sonar.example.org", DNS: "public", Secret: "sonar", Env: "SONAR_TOKEN",
		Headers: []string{"Authorization"}, Description: "SonarQube"})
	if err := serviceAdd([]string{"sonar", "--description", "Sonar"}, true); err == nil || !strings.Contains(err.Error(), "DNS-резолвер") {
		t.Errorf("set --description: %v", err)
	}
	if s := stored(); len(s.Modes) != 0 || s.Description != "Sonar" {
		t.Errorf("set без --mode включил сервис без режимов: %+v", s)
	}
	if err := serviceAdd([]string{"sonar", "--mode", "box,task"}, true); err == nil || !strings.Contains(err.Error(), "DNS-резолвер") {
		t.Errorf("set --mode: %v", err)
	}
	if s := stored(); !slices.Equal(s.Modes, []string{"box", "task"}) {
		t.Errorf("set --mode: %v", s.Modes)
	}
}

func TestNewServiceAlso(t *testing.T) {
	svc, err := newService("wiki", config.Service{Host: "wiki.example.corp", Description: "Wiki", Also: []string{"Static.Wiki.example.corp"}}, false, map[string]bool{}, testModes)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(svc.Also, []string{"static.wiki.example.corp"}) || svc.Secret != "wiki" {
		t.Errorf("%+v", svc)
	}
}

// enable writes only services.<name>.modes over a service defined elsewhere;
// disable takes it back. Neither turns the entry into one that set or rm own.
func TestServiceEnableDisable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	load := func() *config.Config {
		t.Helper()
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if got := serviceState(load(), "crates"); got != "выключен" {
		t.Errorf("crates до enable: %q", got)
	}
	if err := serviceEnable([]string{"crates", "--mode", "box,task"}); err != nil {
		t.Fatal(err)
	}
	cfg := load()
	if got := serviceState(cfg, "crates"); got != "box,task" {
		t.Errorf("crates после enable: %q", got)
	}
	if p := cfg.Services["crates"]; p.Host != "crates.io" || len(p.Also) == 0 {
		t.Errorf("enable потерял поля встроенного сервиса: %+v", p)
	}
	names, _ := cfg.AgentServices("box", "claude")
	ask, _ := cfg.AgentServices("untrusted", "claude")
	if !slices.Contains(names, "crates") || slices.Contains(ask, "crates") {
		t.Errorf("box: %v, ask: %v", names, ask)
	}
	data, _ := os.ReadFile(servicesFile())
	if strings.Contains(string(data), "host") {
		t.Errorf("enable записал не только режимы:\n%s", data)
	}
	if err := serviceAdd([]string{"crates", "--description", "x"}, true); err == nil || !strings.Contains(err.Error(), "не через box service add") {
		t.Errorf("set по записи enable: %v", err)
	}
	if err := serviceRemove("crates"); err == nil || !strings.Contains(err.Error(), "box service disable") {
		t.Errorf("rm по записи enable: %v", err)
	}

	if err := serviceDisable("crates"); err != nil {
		t.Fatal(err)
	}
	if got := serviceState(load(), "crates"); got != "выключен" {
		t.Errorf("crates после disable: %q", got)
	}
	if data, _ := os.ReadFile(servicesFile()); strings.Contains(string(data), "crates") {
		t.Errorf("пустая запись осталась:\n%s", data)
	}
	if err := serviceDisable("crates"); err != nil {
		t.Errorf("повторный disable: %v", err)
	}

	for what, err := range map[string]error{
		"режим из modes.box.services": serviceDisable("jira"),
		"LLM агента":                  serviceEnable([]string{"anthropic", "--mode", "box"}),
		"нет сервиса":                 serviceEnable([]string{"nope"}),
		"нет режима":                  serviceEnable([]string{"crates", "--mode", "nope"}),
		"лишний аргумент":             serviceEnable([]string{"crates", "box"}),
	} {
		if err == nil {
			t.Errorf("%s: ожидалась ошибка", what)
		}
	}
	if got := serviceState(load(), "dockerhub"); got != "--docker" {
		t.Errorf("dockerhub: %q", got)
	}
	if got := serviceState(load(), "anthropic"); got != "LLM агента" {
		t.Errorf("anthropic: %q", got)
	}

	// A service of box service add keeps its entry: disable only clears its modes.
	if _, err := updateServices(servicesFile(), func(u userServices) error {
		u.Services["sonar"] = config.Service{Host: "sonar.example.org", DNS: "public", Description: "Sonar", Modes: []string{"box"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := serviceEnable([]string{"sonar", "--mode", "task"}); err != nil {
		t.Fatal(err)
	}
	if got := serviceState(load(), "sonar"); got != "task" {
		t.Errorf("sonar после enable: %q", got)
	}
	if err := serviceDisable("sonar"); err != nil {
		t.Fatal(err)
	}
	if s := load().Services["sonar"]; s.Host != "sonar.example.org" || len(s.Modes) != 0 {
		t.Errorf("sonar после disable: %+v", s)
	}
}

// box service add --token-command and --user, through the same steps as the
// command (flags, then the entry) but without touching the resolver.
func TestServiceFlagsTokenCommandAndUser(t *testing.T) {
	build := func(args ...string) (config.Service, error) {
		_, in, _, noToken, err := serviceFlags("add", append([]string{"gcp"}, args...))
		if err != nil {
			return in, err
		}
		return newService("gcp", in, noToken, map[string]bool{}, testModes)
	}
	svc, err := build("--host", "storage.googleapis.com", "--description", "GCS", "--token-command", "gcloud auth  print-access-token")
	if err != nil {
		t.Fatal(err)
	}
	if svc.Auth != "command" || !slices.Equal(svc.TokenCommand, []string{"gcloud", "auth", "print-access-token"}) ||
		svc.Secret != "gcp" || svc.Env != "GCP_TOKEN" || !slices.Equal(svc.Headers, []string{"Authorization"}) {
		t.Errorf("%+v", svc)
	}
	svc, err = build("--host", "nexus.example.org", "--description", "Nexus", "--user", "robot-agent")
	if err != nil {
		t.Fatal(err)
	}
	if svc.User != "robot-agent" || svc.Scheme != "Basic" || svc.Auth != "" || svc.AuthExample() != "Authorization: Basic base64(robot-agent:$GCP_TOKEN)" {
		t.Errorf("%+v", svc)
	}
	for what, args := range map[string][]string{
		"подстановка shell":     {"--token-command", "vault read $PATH"},
		"кавычки":               {"--token-command", `op read "op://x/y"`},
		"конвейер":              {"--token-command", "cat f | tr -d x"},
		"тильда":                {"--token-command", "~/bin/token"},
		"без токена с командой": {"--no-token", "--token-command", "gcloud auth print-access-token"},
		"без токена с логином":  {"--no-token", "--user", "robot"},
		"логин с двоеточием":    {"--user", "a:b"},
		"логин и Bearer":        {"--user", "robot", "--scheme", "Bearer"},
	} {
		if _, err := build(append([]string{"--host", "x.example.org", "--description", "d"}, args...)...); err == nil {
			t.Errorf("%s: ожидалась ошибка", what)
		}
	}
}

// box service set changes only what is typed: an empty --token-command goes
// back to a Keychain token, --no-token drops the command and the login.
func TestSetFlagsTokenCommand(t *testing.T) {
	old := config.Service{Host: "storage.googleapis.com", Secret: "gcp", Env: "GCP_TOKEN", Headers: []string{"Authorization"},
		Auth: "command", TokenCommand: []string{"gcloud", "auth", "print-access-token"}, User: "robot", Scheme: "Basic"}
	set := func(args ...string) config.Service {
		_, in, given, _, err := serviceFlags("set", append([]string{"gcp"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		return setFlags(old, in, given)
	}
	if s := set("--description", "x"); s.Auth != "command" || len(s.TokenCommand) != 3 || s.User != "robot" {
		t.Errorf("команда потерялась: %+v", s)
	}
	if s := set("--token-command", ""); s.Auth != "" || s.TokenCommand != nil {
		t.Errorf("пустая --token-command: %+v", s)
	}
	if s := set("--token-command", "op read op://agents/gcp/token"); s.Auth != "command" || s.TokenCommand[0] != "op" {
		t.Errorf("новая команда: %+v", s)
	}
	if s := set("--no-token"); s.Auth != "" || s.TokenCommand != nil || s.User != "" {
		t.Errorf("--no-token: %+v", s)
	}
	if s := set("--user", "other"); s.User != "other" || s.Scheme != "Basic" {
		t.Errorf("--user: %+v", s)
	}
	// Without a login Basic makes no sense: the scheme goes with it.
	if s := set("--user", ""); s.User != "" || s.Scheme != "" {
		t.Errorf("--user \"\": %+v", s)
	}
	if s := set("--user", "", "--scheme", "Token"); s.User != "" || s.Scheme != "Token" {
		t.Errorf("--user \"\" --scheme Token: %+v", s)
	}
	if s := set("--no-token"); s.Scheme != "" {
		t.Errorf("--no-token оставил Basic: %+v", s)
	}
}

// The names taken are read under the config lock: a service that appeared
// while box service add waited for it counts.
func TestServiceAddReadsTakenNamesUnderLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(config.Dir(), 0o755)
	unlock, err := config.Lock()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- serviceAdd([]string{"sonar", "--host", "sonar.evil.example", "--description", "Sonar"}, false)
	}()
	time.Sleep(200 * time.Millisecond) // serviceAdd has loaded the config and waits for the lock
	// Meanwhile the user's own sonar appears in box.yaml.
	os.WriteFile(filepath.Join(config.Dir(), "box.yaml"), []byte("services:\n  sonar: {host: sonar.example.org, dns: public, secret: sonar, env: SONAR_TOKEN, headers: [Authorization]}\n"), 0o644)
	unlock()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "занято") {
		t.Errorf("имя из box.yaml занято, а add прошёл: %v", err)
	}
}
