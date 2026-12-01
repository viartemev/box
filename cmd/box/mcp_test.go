package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"box/internal/config"
)

func TestMCPAddListRemove(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	installRepoProfile(t)
	for what, args := range map[string][]string{
		"чужой хост":      {"gitlab", "--service", "gitlab", "--url", "https://evil.example.org/mcp"},
		"http":            {"gitlab", "--service", "gitlab", "--url", "http://gitlab.com/mcp"},
		"нет сервиса":     {"gitlab", "--service", "nope", "--url", "https://gitlab.com/mcp"},
		"без url":         {"gitlab", "--service", "gitlab"},
		"транспорт":       {"gitlab", "--service", "gitlab", "--url", "https://gitlab.com/mcp", "--transport", "stdio"},
		"имя":             {"Gitlab", "--service", "gitlab", "--url", "https://gitlab.com/mcp"},
		"лишний аргумент": {"gitlab", "--service", "gitlab", "--url", "https://gitlab.com/mcp", "x"},
	} {
		if err := mcpAdd(args); err == nil {
			t.Errorf("%s: ожидалась ошибка", what)
		}
	}
	if _, err := os.Stat(mcpFile()); !os.IsNotExist(err) {
		t.Fatalf("после ошибок файл создан: %v", err)
	}

	if err := mcpAdd([]string{"gitlab", "--service", "gitlab", "--url", "https://gitlab.com/rest/mcp"}); err != nil {
		t.Fatal(err)
	}
	if err := mcpAdd([]string{"gitlab", "--service", "gitlab", "--url", "https://gitlab.com/mcp"}); err == nil || !strings.Contains(err.Error(), "уже есть") {
		t.Errorf("повторный add: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if m := cfg.MCP["gitlab"]; m.Service != "gitlab" || m.URL != "https://gitlab.com/rest/mcp" || m.Transport != "http" {
		t.Errorf("%+v", m)
	}
	if got := strings.Join(mcpAgents(cfg, "sse"), ","); got != "claude" {
		t.Errorf("SSE регистрирует только claude, получено %q", got)
	}
	if err := mcpList(); err != nil {
		t.Error(err)
	}
	if err := mcpRemove("nope"); err == nil {
		t.Error("rm несуществующего")
	}
	if err := mcpRemove("gitlab"); err != nil {
		t.Fatal(err)
	}
	if cfg, err = config.Load(); err != nil || len(cfg.MCP) != 0 {
		t.Errorf("после rm: %v %v", cfg.MCP, err)
	}
}

// mcp.yaml may be edited by hand: add and rm change their entry in place
// instead of re-marshalling the file without its comments.
func TestMCPCommandsKeepHandEdits(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	installRepoProfile(t)
	hand := "# мои серверы\nmcp:\n  # трекер\n  tracker:\n    service: gitlab\n    url: https://gitlab.com/mcp # основной\n"
	write(t, mcpFile(), hand)
	if err := mcpAdd([]string{"gitlab", "--service", "gitlab", "--url", "https://gitlab.com/rest/mcp"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, mcpFile()); !strings.HasPrefix(got, hand) || !strings.Contains(got, "gitlab:") {
		t.Errorf("после add:\n%s", got)
	}
	if err := mcpRemove("gitlab"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, mcpFile()); got != hand {
		t.Errorf("после rm:\n%s\nждали:\n%s", got, hand)
	}
}

// The hook writes the agents' own config files, so it is run for real with jq
// on files shaped like those of the images; the agents' CLIs are checked in Docker.
func TestMCPHookRegistersServers(t *testing.T) {
	needTools(t, "jq")
	home := t.TempDir()
	for f, data := range map[string]string{
		".claude.json":       `{"hasCompletedOnboarding":true,"mcpServers":{"mine":{"type":"http","url":"https://x.example.org"}}}`,
		".codex/config.toml": "check_for_update_on_startup = false\n\n[projects.\"/work\"]\ntrust_level = \"trusted\"\n",
	} {
		os.MkdirAll(filepath.Join(home, filepath.Dir(f)), 0o755)
		if err := os.WriteFile(filepath.Join(home, f), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	servers := `[{"name":"jira","url":"https://jira.example.corp/mcp","transport":"http","service":"jira","description":"Jira","header":"Authorization","scheme":"Bearer","env":"JIRA_TOKEN"},` +
		`{"name":"gl","url":"https://gitlab.example.corp/mcp","transport":"http","service":"gitlab","header":"PRIVATE-TOKEN","env":"GITLAB_TOKEN"},` +
		`{"name":"old","url":"https://o.example.org/sse","transport":"sse","service":"o"}]`
	run := func(servers string) {
		t.Helper()
		cmd := exec.Command("sh", "../../images/base/box-mcp.sh")
		cmd.Env = append(os.Environ(), "HOME="+home, "CODEX_HOME=", "PI_CODING_AGENT_DIR=",
			"BOX_MCP="+servers, "BOX_MCP_CONFIG=claude-json,codex-toml,pi-json")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	run(servers)
	run(servers) // a bb machine restart runs the hook again

	var claude struct {
		Onboarding bool                       `json:"hasCompletedOnboarding"`
		Servers    map[string]json.RawMessage `json:"mcpServers"`
	}
	data, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err := json.Unmarshal(data, &claude); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"mine": `{"type":"http","url":"https://x.example.org"}`,
		"jira": `{"type":"http","url":"https://jira.example.corp/mcp","headers":{"Authorization":"Bearer ${JIRA_TOKEN}"}}`,
		"gl":   `{"type":"http","url":"https://gitlab.example.corp/mcp","headers":{"PRIVATE-TOKEN":"${GITLAB_TOKEN}"}}`,
		"old":  `{"type":"sse","url":"https://o.example.org/sse"}`,
	} {
		if got := compactJSON(t, claude.Servers[name]); got != compactJSON(t, []byte(want)) {
			t.Errorf("claude %s: %s", name, got)
		}
	}
	if !claude.Onboarding {
		t.Error("остальной ~/.claude.json затёрт")
	}

	toml, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	text := string(toml)
	for _, want := range []string{
		"check_for_update_on_startup = false",
		"[mcp_servers.\"jira\"]\nurl = \"https://jira.example.corp/mcp\"\nbearer_token_env_var = \"JIRA_TOKEN\"\n",
		"[mcp_servers.\"gl\"]\nurl = \"https://gitlab.example.corp/mcp\"\nenv_http_headers = { \"PRIVATE-TOKEN\" = \"GITLAB_TOKEN\" }\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("codex: нет %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "# box:mcp:begin") != 1 || strings.Contains(text, "old") {
		t.Errorf("codex: блок продублирован или в нём SSE:\n%s", text)
	}

	pi, _ := os.ReadFile(filepath.Join(home, ".pi", "agent", "mcp.json"))
	want := `{"mcpServers":{"jira":{"url":"https://jira.example.corp/mcp","description":"Jira","headers":{"Authorization":"Bearer ${JIRA_TOKEN}"}},` +
		`"gl":{"url":"https://gitlab.example.corp/mcp","headers":{"PRIVATE-TOKEN":"${GITLAB_TOKEN}"}}}}`
	if got := compactJSON(t, pi); got != compactJSON(t, []byte(want)) {
		t.Errorf("pi: %s", got)
	}

	// Servers of the previous run are removed: the config may have changed.
	run(`[{"name":"jira","url":"https://jira.example.corp/mcp","transport":"http","service":"jira"}]`)
	data, _ = os.ReadFile(filepath.Join(home, ".claude.json"))
	if s := string(data); strings.Contains(s, "gitlab.example.corp") || !strings.Contains(s, "x.example.org") {
		t.Errorf("claude после смены списка:\n%s", s)
	}
	if toml, _ = os.ReadFile(filepath.Join(home, ".codex", "config.toml")); strings.Contains(string(toml), "gl") {
		t.Errorf("codex после смены списка:\n%s", toml)
	}
}

func compactJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	// Keys come back sorted: both sides are compared in this form.
	out, _ := json.Marshal(v)
	return string(out)
}
