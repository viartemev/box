package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func load(t *testing.T, userYAML string) (*Config, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if userYAML != "" {
		dir := filepath.Join(home, ".config", "box")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "box.yaml"), []byte(userYAML), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Load()
}

// The built-in resolver must not depend on one particular LAN: a home router
// address is unreachable elsewhere (and from a LaunchAgent without Local Network access).
func TestDefaultPublicDNSIsNotPrivate(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.DNS.Public) < 2 {
		t.Fatalf("нужен запасной апстрим, есть %v", cfg.DNS.Public)
	}
	for _, a := range cfg.DNS.Public {
		if ip := net.ParseIP(a); ip == nil || ip.IsPrivate() || ip.IsLoopback() {
			t.Errorf("публичный апстрим по умолчанию %q не публичный IP", a)
		}
	}
}

func TestPublicDNSAcceptsScalarAndList(t *testing.T) {
	for yaml, want := range map[string]Addrs{
		"dns:\n  public: 9.9.9.9\n":            {"9.9.9.9"},
		"dns:\n  public: [9.9.9.9, 8.8.4.4]\n": {"9.9.9.9", "8.8.4.4"},
		"dns:\n  listen: 127.0.0.1:5353\n":     {"1.1.1.1", "77.88.8.8", "8.8.8.8"}, // not set: default stays
	} {
		cfg, err := load(t, yaml)
		if err != nil {
			t.Fatalf("%q: %v", yaml, err)
		}
		if !reflect.DeepEqual(cfg.DNS.Public, want) {
			t.Errorf("%q: got %v, want %v", yaml, cfg.DNS.Public, want)
		}
	}
}

func TestDNSValidation(t *testing.T) {
	for _, yaml := range []string{
		"dns:\n  public: []\n", "dns:\n  public: [\"1.1.1.1 evil\"]\n", "dns:\n  corp: \"\"\n",
		// An internal name needs the corporate upstream to resolve.
		"services:\n  x: {host: x.example.corp, dns: corp}\n",
	} {
		if _, err := load(t, yaml); err == nil {
			t.Errorf("%q: ожидалась ошибка валидации", yaml)
		}
	}
	if _, err := load(t, "services:\n  x: {host: x.example.corp, dns: corp}\ndns:\n  corp: 10.0.0.53\n"); err != nil {
		t.Errorf("corp-сервис с dns.corp: %v", err)
	}
}

// The built-in config is the same for every company: no internal hosts, no
// corporate DNS, and the modes reach only public services until a profile adds its own.
func TestBuiltinIsNeutral(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.DNS.Corp) != 0 {
		t.Errorf("dns.corp во встроенном конфиге: %v", cfg.DNS.Corp)
	}
	for name, s := range cfg.Services {
		if s.DNS == "corp" || s.Kind != "" || s.UpstreamCA != "" || s.Rotate != "" {
			t.Errorf("корпоративный сервис во встроенном конфиге: %s %+v", name, s)
		}
	}
	for _, mode := range []string{"untrusted", "box", "task", "machine"} {
		names, err := cfg.AgentServices(mode, "claude")
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			if cfg.Services[n].DNS != "public" {
				t.Errorf("режим %s: сервис %s не публичный", mode, n)
			}
		}
	}
}

// testProfile is a profile like the one box setup writes, with other hosts.
const testProfile = `
dns:
  corp: [10.0.0.53]
services:
  gitlab:
    kind: gitlab
    host: gitlab.example.corp
    description: "GitLab"
    dns: corp
    secret: gitlab
    env: GITLAB_TOKEN
    headers: [Authorization, PRIVATE-TOKEN]
    upstream_ca: ~/.config/box/corp-ca.pem
    rotate: gitlab-pat
    modes: [box, task, machine]
    deny:
      - "POST,PUT,PATCH,DELETE /api/v4/personal_access_tokens*"
  jira:
    kind: jira
    host: jira.example.corp
    description: "Jira"
    dns: corp
    secret: jira
    env: JIRA_TOKEN
    headers: [Authorization]
    modes: [box, task, machine]
`

// loadProfile loads the config with a company profile and an optional box.yaml.
func loadProfile(t *testing.T, profile, userYAML string) (*Config, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "box")
	if err := os.MkdirAll(filepath.Join(dir, "box.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ProfilePath(), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	if userYAML != "" {
		if err := os.WriteFile(filepath.Join(dir, "box.yaml"), []byte(userYAML), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Load()
}

// The profile goes under box.yaml, and box.d over it: a field of a profile
// service can be changed in box.yaml without repeating the rest.
func TestProfileLayerOrder(t *testing.T) {
	cfg, err := loadProfile(t, testProfile+"resources: {cpus: 2, memory: 2G}\n", `
services:
  gitlab:
    agent_user: agent-bot
resources:
  cpus: 6
`)
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.Services["gitlab"]
	if g.AgentUser != "agent-bot" || g.Host != "gitlab.example.corp" || g.Rotate != "gitlab-pat" || g.Secret != "gitlab" {
		t.Errorf("gitlab: поле из box.yaml поверх профиля: %+v", g)
	}
	if home, _ := os.UserHomeDir(); g.UpstreamCA != filepath.Join(home, ".config", "box", "corp-ca.pem") {
		t.Errorf("upstream_ca из профиля: %q", g.UpstreamCA)
	}
	if cfg.Resources.CPUs != 6 || cfg.Resources.Memory != "2G" {
		t.Errorf("box.yaml поверх профиля, профиль поверх встроенного: %+v", cfg.Resources)
	}
	// Any other file of box.d goes over box.yaml, even one sorted before the profile.
	os.WriteFile(filepath.Join(Dir(), "box.d", "0-early.yaml"), []byte("resources: {cpus: 8}\n"), 0o644)
	if cfg, err = Load(); err != nil || cfg.Resources.CPUs != 8 {
		t.Errorf("box.d поверх box.yaml: %v %+v", err, cfg)
	}
	// A candidate profile replaces the file on disk; nil removes it.
	cfg, err = LoadWith(map[string][]byte{ProfileFile: []byte("services:\n  gitlab: {host: other.example.org, dns: public}\n")})
	if err != nil || cfg.Services["gitlab"].Host != "other.example.org" || cfg.Services["gitlab"].AgentUser != "agent-bot" {
		t.Errorf("кандидат профиля: %v %+v", err, cfg)
	}
	// Without the profile, box.yaml names a field of a service nobody defines.
	if _, err := LoadWith(map[string][]byte{ProfileFile: nil}); err == nil {
		t.Error("без профиля services.gitlab из box.yaml — сервис без host, ожидалась ошибка")
	}
}

func TestBoxDOverlayAndPiServices(t *testing.T) {
	for name, yaml := range map[string]string{
		"agents": "agents:\n  pi:\n    providers: [pi-x]\n    files:\n      ~/.pi/agent/models.json: {from: ~/.config/box/pi-models.json, check: pi-models}\n",
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			dir := filepath.Join(home, ".config", "box", "box.d")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			yaml += "services:\n  pi-x: {host: x.example.org, dns: public, secret: pi-x, env: BOX_PI_X_KEY, headers: [Authorization]}\n"
			if err := os.WriteFile(filepath.Join(dir, "pi-providers.yaml"), []byte(yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := cfg.Agents["claude"]; !ok || cfg.Agents["pi"].Image == "" || cfg.Agents["pi"].LLM != "anthropic-pi" {
				t.Fatal("overlay затёр агентов по умолчанию")
			}
			pi, _ := cfg.AgentServices("untrusted", "pi")
			claude, _ := cfg.AgentServices("untrusted", "claude")
			if !slices.Contains(pi, "pi-x") || slices.Contains(claude, "pi-x") {
				t.Errorf("сервис провайдера должен быть только у pi: pi=%v claude=%v", pi, claude)
			}
			if m, _ := cfg.MachineServices(); !slices.Contains(m, "pi-x") {
				t.Errorf("машина: нет pi-x в %v", m)
			}
			if !cfg.LLMServices()["pi-x"] {
				t.Error("провайдер pi должен быть скрыт от агента как LLM")
			}
			if _, err := cfg.AgentFiles("pi"); err == nil {
				t.Error("ожидалась ошибка: файла models.json нет")
			}
			from := filepath.Join(home, ".config", "box", "pi-models.json")
			os.WriteFile(from, []byte(`{"providers":{"x":{"baseUrl":"https://x.example.org","apiKey":"real-key"}}}`), 0o644)
			if _, err := cfg.AgentFiles("pi"); err == nil {
				t.Error("models.json с настоящим ключом принят")
			}
			os.WriteFile(from, []byte(`{"providers":{"x":{"baseUrl":"https://x.example.org","apiKey":"$BOX_PI_X_KEY"}}}`), 0o644)
			if files, err := cfg.AgentFiles("pi"); err != nil || files[PiModelsPath] == "" {
				t.Errorf("AgentFiles: %v %v", files, err)
			}
			if files, _ := cfg.AgentFiles("claude"); len(files) != 0 {
				t.Errorf("файлы pi у claude: %v", files)
			}
		})
	}
}

func TestAgentAndToolValidation(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, yaml := range []string{
		"agents:\n  x: {image: x, command: [x], llm: nope}\n",
		"agents:\n  x: {image: x, command: [x], llm: anthropic, providers: [nope]}\n",
		"agents:\n  x: {image: x, llm: anthropic}\n",
		"agents:\n  x: {image: x, command: [x], llm: anthropic, instructions: [/etc/profile]}\n",
		"agents:\n  x: {image: x, command: [x], llm: anthropic, instructions: [~/../x]}\n",
		"agents:\n  x: {image: x, command: [x], llm: anthropic, files: {~/a: {from: /etc/passwd}}}\n",
		"agents:\n  x: {image: x, command: [x], llm: anthropic, files: {/etc/a: {from: ~/.config/box/a}}}\n",
		"agents:\n  x: {image: x, command: [x], llm: anthropic, files: {~/a: {from: ~/.config/box/a, check: magic}}}\n",
		"agents:\n  x: {image: x, command: [x], llm: anthropic, files: {~/a: {from: ~/.config/box/a}}}\n  y: {image: y, command: [y], llm: anthropic, files: {~/a: {from: ~/.config/box/b}}}\n",
		"default_agent: nope\n",
		"machine:\n  agents: [claude, nope]\n",
		"agents:\n  x: {image: x, command: [x], llm: anthropic, description: \"a\\nb\"}\n",
		"services:\n  x: {host: x.org, dns: public, auth: magic}\n",
		"services:\n  x: {host: x.org, dns: public, token_pattern: '('}\n",
		"tools:\n  jq: {url: https://x.org/jq}\n",
		"tools:\n  jq: {url: http://x.org/jq, sha256: " + sha + "}\n",
		"tools:\n  Jq: {url: https://x.org/jq, sha256: " + sha + "}\n",
		"tools:\n  jq: {url: https://x.org/jq, sha256: " + sha + ", bin: ../jq}\n",
		"tools:\n  jq: {url: https://x.org/jq, sha256: " + sha + ", services: [nope]}\n",
		// state: paths in the home, not nested, apart from what box writes at every start.
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, state: [/var/x]}\n",
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, state: [~/../x]}\n",
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, state: [~/.]}\n",
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, state: [~/.x/]}\n",
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, state: [\"~/a:b\"]}\n",
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, state: [~/.x, ~/.x/s]}\n",
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, instructions: [~/.x/AGENTS.md], state: [~/.x]}\n",
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, files: {~/.x/c.json: {from: ~/.config/box/x.json}}, state: [~/.x]}\n",
		"agents:\n  claude: {state: [~/.claude]}\n",
		"agents:\n  My_Agent: {image: x, command: [x], llm: anthropic, state: [~/.x/s]}\n",
		"tools:\n  jq: {url: https://x.org/jq, sha256: " + sha + ", dir: true}\n",
		"tools:\n  jq: {url: https://x.org/jq.tar.bz2, sha256: " + sha + "}\n",
	} {
		if _, err := load(t, yaml); err == nil {
			t.Errorf("принято:\n%s", yaml)
		}
	}
	for _, yaml := range []string{
		"agents:\n  x: {image: x, command: [x], llm: anthropic, instructions: [~/.x/AGENTS.md], files: {~/.x/c.json: {from: ~/.config/box/x.json}}}\n",
		"tools:\n  jq: {url: https://x.org/jq, sha256: " + sha + ", services: [goproxy]}\n",
		"tools:\n  aws: {url: https://x.org/aws.zip, sha256: " + sha + ", dir: true, bin: aws/dist/aws}\n",
		"agents:\n  xa: {image: x, command: [x], llm: anthropic, instructions: [~/.x/AGENTS.md], state: [~/.x/sessions, ~/.x/history]}\n",
		"agents:\n  claude: {state: []}\n",
	} {
		if _, err := load(t, yaml); err != nil {
			t.Errorf("%s: %v", yaml, err)
		}
	}
}

// An agent's variable must not replace what box sets or a service's
// placeholder, and a bb machine cannot give one variable two values.
func TestAgentEnvValidation(t *testing.T) {
	const x = "  x: {image: x, command: [x], llm: anthropic, env: "
	for want, yaml := range map[string]string{
		"имя переменной":                  "agents:\n" + x + "{\"A B\": v}}\n",
		"env.PATH — переменная":           "agents:\n" + x + "{PATH: /tmp}}\n",
		"env.BOX_X — переменная":          "agents:\n" + x + "{BOX_X: v}}\n",
		"env.MSB_X — переменная":          "agents:\n" + x + "{MSB_X: v}}\n",
		"переменная сервиса anthropic":    "agents:\n" + x + "{CLAUDE_CODE_OAUTH_TOKEN: v}}\n",
		"переменная сервиса anthropic-pi": "agents:\n" + x + "{ANTHROPIC_OAUTH_TOKEN: v}}\n", // expose
		"env.A — значение в одну строку":  "agents:\n" + x + "{A: \"a\\nb\"}}\n",
		"у агента claude уже с другим":    "agents:\n  claude: {env: {ANTHROPIC_MODEL: a}}\n  pi: {env: {ANTHROPIC_MODEL: b}}\n",
	} {
		if _, err := load(t, yaml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено: %v", yaml, want, err)
		}
	}
	cfg, err := load(t, `
agents:
  claude: {env: {ANTHROPIC_BASE_URL: "https://llm.example.corp", ANTHROPIC_MODEL: m}}
  pi: {env: {ANTHROPIC_MODEL: m}}
  x: {image: x, command: [x], llm: anthropic, env: {ANTHROPIC_MODEL: other}}
`)
	if err != nil {
		t.Fatal(err) // the same value in the machine; x is not in bb
	}
	if a := cfg.Agents["claude"]; a.Env["ANTHROPIC_BASE_URL"] != "https://llm.example.corp" || a.LLM != "anthropic" {
		t.Errorf("agents.claude: %+v", a)
	}
}

func TestToolArchive(t *testing.T) {
	for url, want := range map[string]string{
		"https://x.org/jq":                       "",
		"https://x.org/jq-linux-arm64":           "",
		"https://x.org/v1.2/kubectl":             "",
		"https://x.org/a.tar.gz":                 "tar.gz",
		"https://x.org/a.TGZ":                    "tar.gz",
		"https://x.org/a.tar.xz":                 "tar.xz",
		"https://x.org/a.zip?download=1":         "zip",
		"https://x.org/a.tar":                    "tar",
		"https://x.org/a.tar.bz2":                "error",
		"https://x.org/a.7z":                     "error",
		"https://x.org/a.gz":                     "error",
		"https://x.org/sentry-cli_2.0_arm64.deb": "error",
	} {
		got, err := ToolArchive(url)
		if err != nil {
			got = "error"
			if !strings.Contains(err.Error(), "не поддерживается") {
				t.Errorf("%s: %v", url, err)
			}
		}
		if got != want {
			t.Errorf("%s: %q, ожидалось %q", url, got, want)
		}
	}
	// With parameters and no archive suffix the format is a guess: refused.
	for _, url := range []string{"https://x.org/download?file=jq.tar.gz", "https://x.org/jq?X-Amz-Signature=1"} {
		if _, err := ToolArchive(url); err == nil || !strings.Contains(err.Error(), "с параметрами") {
			t.Errorf("%s: %v", url, err)
		}
	}
}

func TestCheckPiModelsRejectsRealKeys(t *testing.T) {
	for in, ok := range map[string]bool{
		`{"providers":{"a":{"apiKey":"$BOX_PI_A_KEY"}}}`:             true,
		`{"providers":{"a":{"baseUrl":"https://x"}}}`:                true,
		`{"providers":{"a":{"apiKey":"sk-real"}}}`:                   false,
		`{"providers":{"a":{"apiKey":"!pass show a"}}}`:              false,
		`{"providers":{"a":{"apiKey":"$$literal"}}}`:                 false,
		`{"providers":{"a":{"apiKey":"$K","headers":{"x":"real"}}}}`: false,
		`{"providers":{"a":{"apiKey":"$K","headers":{"x":"$HDR"}}}}`: true,
		`nope`: false,
	} {
		if err := CheckPiModels([]byte(in)); (err == nil) != ok {
			t.Errorf("%s: err=%v, ok=%v", in, err, ok)
		}
	}
}

func TestCheckPiModelsStrictRefsAndURLs(t *testing.T) {
	cases := map[string]bool{
		`{"providers":{"a":{"apiKey":"$BOX_PI_A_KEY"}}}`:                                    true,
		`{"providers":{"a":{"apiKey":"$BOX_PI_A_KEY;REAL-LOOKING-VALUE"}}}`:                 false,
		`{"providers":{"a":{"apiKey":"$BOX_PI_A_KEY REAL-LOOKING-VALUE"}}}`:                 false,
		`{"providers":{"a":{"apiKey":"$"}}}`:                                                false,
		`{"providers":{"a":{"apiKey":"$K","headers":{"x":"$H-REAL-LOOKING-VALUE"}}}}`:       false,
		`{"providers":{"a":{"baseUrl":"https://api.example.org/v1"}}}`:                      true,
		`{"providers":{"a":{"baseUrl":"https://api.example.org/v1?api-version=2024-01"}}}`:  true,
		`{"providers":{"a":{"baseUrl":"https://user:REAL-LOOKING-VALUE@api.example.org"}}}`: false,
		`{"providers":{"a":{"baseUrl":"https://api.example.org/v1?api_key=REAL-LOOKING"}}}`: false,
		`{"providers":{"a":{"baseUrl":"https://api.example.org/v1?Token=REAL-LOOKING"}}}`:   false,
		`{"providers":{"a":{"baseUrl":"https://api.example.org/v1#access_token=REAL"}}}`:    false,
	}
	for in, ok := range cases {
		if err := CheckPiModels([]byte(in)); (err == nil) != ok {
			t.Errorf("%s: err=%v, ожидалось ok=%v", in, err, ok)
		}
	}
}

func TestServiceModesAddServiceToMode(t *testing.T) {
	cfg, err := load(t, `
services:
  sonar:
    host: sonar.example.org
    dns: public
    secret: sonar
    env: SONAR_TOKEN
    headers: [Authorization]
    description: "SonarQube"
    modes: [box, machine]
`)
	if err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string]bool{"box": true, "machine": true, "task": false, "untrusted": false} {
		names, err := cfg.AgentServices(mode, "claude")
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(names, "sonar") != want {
			t.Errorf("режим %s: sonar в %v, ожидалось %v", mode, names, want)
		}
	}
	machine, _ := cfg.MachineServices()
	if !slices.Contains(machine, "sonar") {
		t.Errorf("машина без sonar: %v", machine)
	}
}

func TestServiceUnknownModeIsRejected(t *testing.T) {
	_, err := load(t, "services:\n  x:\n    host: x.example.org\n    dns: public\n    modes: [nope]\n")
	if err == nil {
		t.Fatal("ожидалась ошибка про неизвестный режим")
	}
}

func TestAuthExample(t *testing.T) {
	cases := []struct {
		s    Service
		want string
	}{
		{Service{Env: "J", Headers: []string{"Authorization"}}, "Authorization: Bearer $J"},
		{Service{Env: "J", Headers: []string{"Authorization"}, Scheme: "Basic"}, "Authorization: Basic $J"},
		{Service{Env: "G", Headers: []string{"PRIVATE-TOKEN"}}, "PRIVATE-TOKEN: $G"},
		{Service{Env: "N"}, ""},
		{Service{Env: "N", Headers: []string{"Authorization"}, User: "robot", Scheme: "Basic"}, "Authorization: Basic base64(robot:$N)"},
	}
	for _, c := range cases {
		if got := c.s.AuthExample(); got != c.want {
			t.Errorf("%+v: %q, ожидалось %q", c.s, got, c.want)
		}
	}
}

func TestBuiltInServicesHaveDescriptions(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range cfg.Services {
		if s.Secret != "" && s.Description == "" {
			t.Errorf("у встроенного сервиса %s нет description", name)
		}
	}
}

func TestServiceEnvMustBeOwn(t *testing.T) {
	cases := map[string]string{
		"чужая переменная":  "env: CLAUDE_CODE_OAUTH_TOKEN",
		"переменная expose": "env: ANTHROPIC_OAUTH_TOKEN",
		"системная":         "env: PATH",
		"переменная box":    "env: BOX_SERVICES",
		"префикс msb":       "env: MSB_X",
	}
	for what, env := range cases {
		_, err := load(t, "services:\n  x:\n    host: x.example.org\n    dns: public\n    secret: x\n    "+env+"\n    headers: [Authorization]\n")
		if err == nil {
			t.Errorf("%s: ожидалась ошибка", what)
		}
	}
}

func TestServiceDescriptionIsOneLine(t *testing.T) {
	for _, d := range []string{`"a\nb"`, `"a <!-- box:services:end -->"`} {
		if _, err := load(t, "services:\n  x:\n    host: x.example.org\n    dns: public\n    description: "+d+"\n"); err == nil {
			t.Errorf("%s: ожидалась ошибка", d)
		}
	}
}

func TestPartialOverrideKeepsOtherFields(t *testing.T) {
	c, err := loadProfile(t, testProfile, `
services:
  gitlab:
    host: gitlab.example.com
  jira:
    headers: [X-Token]
agents:
  claude:
    image: my-claude:latest
`)
	if err != nil {
		t.Fatal(err)
	}
	g := c.Services["gitlab"]
	if g.Host != "gitlab.example.com" || g.Secret != "gitlab" || g.Env != "GITLAB_TOKEN" || len(g.Headers) != 2 || g.Rotate != "gitlab-pat" {
		t.Errorf("gitlab: остальные поля потеряны: %+v", g)
	}
	if j := c.Services["jira"]; !slices.Equal(j.Headers, []string{"X-Token"}) || j.Secret != "jira" {
		t.Errorf("jira: список заменяется целиком, остальное остаётся: %+v", j)
	}
	if a := c.Agents["claude"]; a.Image != "my-claude:latest" || len(a.Command) == 0 || a.LLM != "anthropic" {
		t.Errorf("agents.claude: %+v", a)
	}
}

// box task needs a fork by default; pushing to the project itself is an explicit choice.
func TestTaskTarget(t *testing.T) {
	cases := map[string]bool{
		"":                                  false,
		"task:\n  fork_namespace: agents\n": true,
		"task:\n  push_to_project: true\n":  true,
	}
	for user, ok := range cases {
		c, err := load(t, user)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Task.CheckTarget(); (err == nil) != ok {
			t.Errorf("%q: ожидали ok=%v, ошибка: %v", user, ok, err)
		}
	}
}

func TestInvalidConfigIsRejected(t *testing.T) {
	for want, yaml := range map[string]string{
		"agents.claude: нужны image и command": "agents: {claude: {command: []}}",
		"agents.x: нужны image и command":      "agents: {x: {command: [x], llm: anthropic}}",
		"agents.claude: llm":                   "agents: {claude: {llm: nope}}",
		"default_agent":                        "default_agent: nope",
		"режимы встроены":                      "modes: {box: {on_violation: ignore}}",
		"resources.cpus":                       "resources: {cpus: 0}",
		"resources.memory":                     "resources: {memory: lots}",
		"dns.listen":                           "dns: {listen: localhost}",
		"services.x: host":                     "services: {x: {host: \"https://x.example.com/api\", dns: public}}",
		"services.y: host — имя":               "services: {y: {host: 10.0.0.1, dns: public}}",
		"services.e: httpbin.org":              "services: {e: {host: httpbin.org, dns: public, secret: e, env: E_TOKEN, headers: [Authorization]}}",
		"services.h: некорректное имя":         "services: {h: {host: h.example.com, dns: public, secret: h, env: H_TOKEN, headers: [\"X Bad\"]}}",
		"services.v: env":                      "services: {v: {host: v.example.com, dns: public, secret: v, env: \"A B\", headers: [Authorization]}}",
		"services.r: deny: правило":            "services: {r: {host: r.example.com, dns: public, deny: [\"get /x\"]}}",
		"services.p: правила allow и deny":     "services: {p: {host: p.example.com, dns: public, port: 8443, allow: [\"GET *\"]}}",
	} {
		if _, err := load(t, yaml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено: %v", yaml, want, err)
		}
	}
}

// Behaviour follows kind, not the name: a renamed GitLab keeps working, and a
// second service of kind gitlab is an error instead of a silent break.
func TestKindsNotNames(t *testing.T) {
	c, err := loadProfile(t, testProfile, `
services:
  code: {kind: gitlab, host: code.example.com, dns: corp, secret: code, env: GITLAB_TOKEN, headers: [PRIVATE-TOKEN]}
  gitlab: {kind: "", env: OLD_GITLAB_TOKEN}
dns: {corp: 10.0.0.53}
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ServicesOfKind("gitlab"); !slices.Equal(got, []string{"code"}) {
		t.Errorf("kind gitlab: %v", got)
	}
	if _, err := load(t, "services: {code: {kind: gitlab, host: code.example.com, dns: public}, gl: {kind: gitlab, host: gl.example.com, dns: public}}"); err == nil || !strings.Contains(err.Error(), "только у одного") {
		t.Errorf("два GitLab: %v", err)
	}
	if _, err := load(t, "services: {code: {kind: svn, host: code.example.com, dns: public}}"); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Errorf("неизвестный kind: %v", err)
	}
	if _, err := load(t, "docker: {services: [nope]}"); err == nil {
		t.Error("docker.services с неизвестным сервисом: ожидалась ошибка")
	}
	// box task --jira reads the issue from the service of kind jira.
	if got := c.ServicesOfKind("jira"); !slices.Equal(got, []string{"jira"}) {
		t.Errorf("kind jira по умолчанию: %v", got)
	}
	if _, err := loadProfile(t, testProfile, "services: {tracker: {kind: jira, host: tracker.example.com, dns: corp}}"); err == nil || !strings.Contains(err.Error(), "jira может быть только у одного") {
		t.Errorf("две Jira: %v", err)
	}
}

func TestNotifyWebhook(t *testing.T) {
	if _, err := load(t, "task: {notify_webhook: https://chat.example.com/hooks/abc}"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"http://chat.example.com/hooks/abc", "chat.example.com/hooks", "https://"} {
		if _, err := load(t, "task: {notify_webhook: \""+bad+"\"}"); err == nil || !strings.Contains(err.Error(), "notify_webhook") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// The image reads the GitLab placeholder from GITLAB_TOKEN only (git's credential
// helper, ~/.netrc for Go, glab): another name would leave them without a token.
func TestGitLabEnv(t *testing.T) {
	for yaml, ok := range map[string]bool{
		"":                                      true,
		"services: {gitlab: {env: CODE_TOKEN}}": false,
		"services: {gitlab: {kind: \"\", env: CODE_TOKEN}}":           true,
		"services: {gitlab: {secret: \"\", env: \"\", rotate: \"\"}}": true,
	} {
		_, err := loadProfile(t, testProfile, yaml)
		if ok && err != nil {
			t.Errorf("%q: %v", yaml, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "env должен быть GITLAB_TOKEN") || !strings.Contains(err.Error(), "git, go и glab")) {
			t.Errorf("%q: ожидалась ошибка про GITLAB_TOKEN, получено: %v", yaml, err)
		}
	}
}

// git authorizes on any host marked git: true, besides the GitLab of kind gitlab.
// git sends the token as Basic in Authorization, so that header is required.
func TestGitHosts(t *testing.T) {
	c, err := loadProfile(t, testProfile, `
services:
  github: {host: github.com, dns: public, git: true, git_user: x-access-token, secret: github, env: GITHUB_TOKEN, headers: [authorization]}
  gitea: {host: gitea.example.com, dns: corp, git: true, secret: gitea, env: GITEA_TOKEN, headers: [Authorization]}
`)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"gitlab": "oauth2", "github": "x-access-token", "gitea": "oauth2", "jira": ""} {
		s := c.Services[name]
		if s.GitHost() != (want != "") {
			t.Errorf("%s: GitHost=%v", name, s.GitHost())
		}
		if want != "" && s.GitLogin() != want {
			t.Errorf("%s: логин %q, ожидали %q", name, s.GitLogin(), want)
		}
	}
	bad := map[string]string{
		"git: true — нужны":               "services: {g: {host: g.example.com, dns: public, git: true}}",
		"git: true — нужны secret":        "services: {g: {host: g.example.com, dns: public, git: true, secret: g, env: G_TOKEN, headers: [PRIVATE-TOKEN]}}",
		"git_user — только вместе":        "services: {jira: {git_user: x-access-token}}",
		"git_user — логин":                "services: {g: {host: g.example.com, dns: public, git: true, git_user: \"a b\", secret: g, env: G_TOKEN, headers: [Authorization]}}",
		"git на хосте":                    "services: {g: {host: gitlab.example.corp, dns: corp, git: true, secret: g, env: G_TOKEN, headers: [Authorization]}}",
		"переменная BOX_GIT_HOSTS занята": "services: {g: {host: g.example.com, dns: public, secret: g, env: BOX_GIT_HOSTS, headers: [Authorization]}}",
		"для git на втором GitLab":        "services: {code: {kind: gitlab, host: code.example.com, dns: corp}}",
	}
	for want, y := range bad {
		if _, err := loadProfile(t, testProfile, y); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено: %v", y, want, err)
		}
	}
}

// GOPRIVATE takes modules past the proxy and sum.golang.org. A public forge
// hosts public modules too, so it gets only the paths go_private names.
func TestGoPrivatePatterns(t *testing.T) {
	c, err := loadProfile(t, testProfile, `
services:
  github: {host: github.com, dns: public, git: true, secret: github, env: GITHUB_TOKEN, headers: [Authorization]}
  acme: {host: gitlab.com, dns: public, git: true, secret: acme, env: ACME_TOKEN, headers: [Authorization], go_private: [gitlab.com/acme/*]}
  gitea: {host: gitea.example.com, dns: corp, git: true, secret: gitea, env: GITEA_TOKEN, headers: [Authorization]}
`)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]string{
		"gitlab": {"gitlab.example.corp"},
		"gitea":  {"gitea.example.com"},
		"github": nil,
		"acme":   {"gitlab.com/acme/*"},
		"jira":   nil,
	} {
		if got := c.Services[name].GoPrivatePatterns(); !slices.Equal(got, want) {
			t.Errorf("%s: %v, ожидали %v", name, got, want)
		}
	}
	github := "services:\n  github: {host: github.com, dns: public, git: true, secret: github, env: GITHUB_TOKEN, headers: [Authorization], go_private: [%s]}\n"
	for _, tc := range []struct{ yaml, want string }{
		{"services: {jira: {go_private: [jira.example.corp]}}", "go_private — только вместе"},
		{fmt.Sprintf(github, `"github.com/a,github.com/b"`), "без запятых и пробелов"},
		{fmt.Sprintf(github, `"github.com/a b"`), "без запятых и пробелов"},
		{fmt.Sprintf(github, `"github.com/["`), "без запятых и пробелов"},
		{fmt.Sprintf(github, `""`), "без запятых и пробелов"},
		{fmt.Sprintf(github, "evil.example.com/x"), "начинаться с хоста сервиса github.com"},
		{fmt.Sprintf(github, `"*/x"`), "начинаться с хоста сервиса github.com"},
		{fmt.Sprintf(github, "github.com.evil.example.com"), "начинаться с хоста сервиса github.com"},
	} {
		if _, err := loadProfile(t, testProfile, tc.yaml); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено: %v", tc.yaml, tc.want, err)
		}
	}
	if _, err := loadProfile(t, testProfile, fmt.Sprintf(github, "github.com/acme")); err != nil {
		t.Errorf("шаблон без *: %v", err)
	}
}

func TestGoProxyAndSumDBMustBeServices(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Go.ProxyHost() != "proxy.golang.org" || cfg.Go.SumDBHost() != "sum.golang.org" {
		t.Errorf("go по умолчанию: %+v", cfg.Go)
	}
	bad := map[string]string{
		"прокси вне services":  "go:\n  proxy: https://goproxy.example.org\n",
		"список с direct":      "go:\n  proxy: https://proxy.golang.org,direct\n",
		"http":                 "go:\n  proxy: http://proxy.golang.org\n",
		"sumdb вне services":   "go:\n  sumdb: sum.example.org\n",
		"url sumdb вне списка": "go:\n  sumdb: sum.golang.org https://sum.example.org/x\n",
	}
	for what, y := range bad {
		if _, err := load(t, y); err == nil {
			t.Errorf("%s: ожидалась ошибка", what)
		}
	}
	corp := "go:\n  proxy: https://nexus.example.corp/repository/go/\n  sumdb: \"off\"\nservices:\n  goproxy: {host: nexus.example.corp, dns: corp}\ndns: {corp: 10.0.0.53}\n"
	cfg, err = load(t, corp)
	if err != nil {
		t.Fatalf("корпоративный прокси: %v", err)
	}
	if cfg.Go.SumDBHost() != "" || !cfg.GoEnabled([]string{"goproxy"}) || cfg.GoEnabled([]string{"anthropic"}) {
		t.Errorf("корпоративный прокси: %+v", cfg.Go)
	}
}

func TestGoOnlyWhereProxyIsReachable(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string]bool{"untrusted": false, "box": true, "task": true} {
		names, err := cfg.AgentServices(mode, "claude")
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.GoEnabled(names); got != want {
			t.Errorf("%s: Go доступен = %v, ожидали %v", mode, got, want)
		}
	}
}

func TestInvalidZoneHostRefused(t *testing.T) {
	if errs := (Service{Host: "config.box.invalid", DNS: "public"}).Check("x"); len(errs) == 0 {
		t.Fatal("хост в .invalid принят")
	}
}

// An MCP server is an ordinary service to the sandbox: msb substitutes the token
// only for the service's host, so the URL must be on that host and port, over https.
func TestMCPValidation(t *testing.T) {
	const svc = "services:\n  sonar: {host: sonar.example.org, dns: public, secret: sonar, env: SONAR_TOKEN, headers: [Authorization]}\n" +
		"  nexus: {host: nexus.example.org, dns: public, port: 8443}\n"
	for _, mcp := range []string{
		"mcp:\n  s: {service: sonar, url: http://sonar.example.org/mcp}\n",
		"mcp:\n  s: {service: sonar, url: https://evil.example.org/mcp}\n",
		"mcp:\n  s: {service: sonar, url: https://sonar.example.org.evil.org/mcp}\n",
		"mcp:\n  s: {service: sonar, url: https://sonar.example.org:8443/mcp}\n",
		"mcp:\n  s: {service: nexus, url: https://nexus.example.org/mcp}\n",
		"mcp:\n  s: {service: sonar, url: https://u:p@sonar.example.org/mcp}\n",
		"mcp:\n  s: {service: sonar, url: 'https://sonar.example.org/mcp?token=x'}\n",
		"mcp:\n  s: {service: sonar, url: 'https://sonar.example.org/mcp\"x'}\n",
		"mcp:\n  s: {service: sonar, url: sonar.example.org/mcp}\n",
		"mcp:\n  s: {service: nope, url: https://sonar.example.org/mcp}\n",
		"mcp:\n  s: {service: sonar, url: https://sonar.example.org/mcp, transport: stdio}\n",
		"mcp:\n  S: {service: sonar, url: https://sonar.example.org/mcp}\n",
		"agents:\n  claude: {mcp_config: vscode}\n",
	} {
		if _, err := load(t, svc+mcp); err == nil {
			t.Errorf("принято:\n%s", mcp)
		}
	}
	cfg, err := load(t, svc+"mcp:\n  s: {service: sonar, url: https://sonar.example.org/mcp}\n"+
		"  n: {service: nexus, url: 'https://nexus.example.org:8443/sse', transport: sse}\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCP["s"].Transport != "http" || cfg.MCP["n"].Transport != "sse" {
		t.Errorf("транспорт: %+v", cfg.MCP)
	}
	for agent, want := range map[string]string{"claude": "claude-json", "codex": "codex-toml", "pi": "pi-json"} {
		if got := cfg.Agents[agent].MCPConfig; got != want {
			t.Errorf("%s: mcp_config %q, ожидался %q", agent, got, want)
		}
	}
}

func TestAuthHeader(t *testing.T) {
	for _, c := range []struct {
		s              Service
		header, scheme string
	}{
		{Service{Env: "J", Headers: []string{"Authorization"}}, "Authorization", "Bearer"},
		{Service{Env: "J", Headers: []string{"Authorization"}, Scheme: "Token"}, "Authorization", "Token"},
		{Service{Env: "G", Headers: []string{"PRIVATE-TOKEN"}}, "PRIVATE-TOKEN", ""},
		{Service{Headers: []string{"Authorization"}}, "", ""},
	} {
		if h, s := c.s.AuthHeader(); h != c.header || s != c.scheme {
			t.Errorf("%+v: %q %q", c.s, h, s)
		}
	}
}

// The also hosts are names of the same service: the same DNS group as its host.
func TestAlsoHostsInDNS(t *testing.T) {
	cfg, err := loadProfile(t, testProfile, `
services:
  wiki:
    host: wiki.example.corp
    also: [static.wiki.example.corp]
    dns: corp
    secret: wiki
    env: WIKI_TOKEN
    headers: [Authorization]
`)
	if err != nil {
		t.Fatal(err)
	}
	corp, public := cfg.DNSNames()
	if !slices.Contains(corp, "static.wiki.example.corp") || slices.Contains(public, "static.wiki.example.corp") {
		t.Errorf("also corp-сервиса: corp=%v public=%v", corp, public)
	}
	for _, h := range []string{"registry-1.docker.io", "auth.docker.io", "production.cloudflare.docker.com", "files.pythonhosted.org"} {
		if !slices.Contains(public, h) {
			t.Errorf("нет %s в public: %v", h, public)
		}
	}
	if got := cfg.Services["wiki"].Hosts(); !slices.Equal(got, []string{"wiki.example.corp", "static.wiki.example.corp"}) {
		t.Errorf("Hosts: %v", got)
	}
}

func TestAlsoValidation(t *testing.T) {
	svc := func(also string) string {
		return "services: {x: {host: x.example.org, dns: public, secret: x, env: X_TOKEN, headers: [Authorization], also: " + also + "}}"
	}
	for _, c := range []struct{ also, want string }{
		{`["https://cdn.example.org"]`, "also — имя хоста"},
		{"[localhost]", "also — имя хоста"},
		{"[10.0.0.1]", "also — имя, а не IP"},
		{`["*.example.org"]`, "also — маски"},
		{"[httpbin.org]", "httpbin.org возвращает"},
		{"[x.example.org]", "x.example.org уже есть"},
		{"[cdn.example.org, cdn.example.org]", "cdn.example.org уже есть"},
	} {
		if _, err := load(t, svc(c.also)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("also: %s: ожидалась ошибка с %q, получено: %v", c.also, c.want, err)
		}
	}
	// The proxy may be any name of a service, also included.
	if _, err := load(t, "go: {proxy: https://cdn.example.org}\nservices: {x: {host: x.example.org, also: [cdn.example.org], dns: public}}"); err != nil {
		t.Errorf("go.proxy на хосте из also: %v", err)
	}
}

// Docker Hub is one service with its other hosts in also.
func TestDockerHubIsOneService(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Docker.Services, []string{"dockerhub"}) || len(cfg.Services["dockerhub"].Also) != 3 {
		t.Errorf("docker: %v %+v", cfg.Docker.Services, cfg.Services["dockerhub"])
	}
}

// The presets are off until the user turns them on: in no mode and no machine.
func TestPresetsAreOff(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	presets := []string{"crates", "maven-central", "github-releases"}
	for _, p := range presets {
		s, ok := cfg.Services[p]
		if !ok || len(s.Also) == 0 || s.Secret != "" || len(s.Modes) != 0 {
			t.Errorf("пресет %s: %+v", p, s)
		}
	}
	for mode := range cfg.Modes {
		names, _ := cfg.AgentServices(mode, "claude")
		for _, p := range presets {
			if slices.Contains(names, p) {
				t.Errorf("режим %s: пресет %s включён", mode, p)
			}
		}
	}
	machine, _ := cfg.MachineServices()
	for _, p := range presets {
		if slices.Contains(machine, p) {
			t.Errorf("машина: пресет %s включён", p)
		}
	}
}

// default_agent is set in box.yaml by hand and in box.d/agents.yaml by box
// agents default; the latter wins, and box must be able to say so.
func TestDefaultAgentFrom(t *testing.T) {
	cfg, err := load(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultAgent != "claude" || len(cfg.DefaultAgentFrom) != 0 {
		t.Errorf("встроенный: %s %v", cfg.DefaultAgent, cfg.DefaultAgentFrom)
	}
	cfg, err = load(t, "default_agent: codex\n")
	if err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(Dir(), "box.yaml")
	if cfg.DefaultAgent != "codex" || !slices.Equal(cfg.DefaultAgentFrom, []string{user}) {
		t.Errorf("box.yaml: %s %v", cfg.DefaultAgent, cfg.DefaultAgentFrom)
	}
	agents := filepath.Join(Dir(), "box.d", "agents.yaml")
	os.MkdirAll(filepath.Dir(agents), 0o755)
	os.WriteFile(agents, []byte("default_agent: pi\n"), 0o644)
	os.WriteFile(filepath.Join(Dir(), "box.d", "services.yaml"), []byte("services: {}\n"), 0o644)
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultAgent != "pi" || !slices.Equal(cfg.DefaultAgentFrom, []string{user, agents}) {
		t.Errorf("box.yaml и box.d: %s %v", cfg.DefaultAgent, cfg.DefaultAgentFrom)
	}
}

func TestToolchainValidation(t *testing.T) {
	bad := map[string]string{
		"имя go":               "toolchains: {go: {services: [goproxy]}}",
		"имя с заглавной":      "toolchains: {Npm: {services: [npm]}}",
		"без сервисов":         "toolchains: {x: {env: {X_URL: https://registry.npmjs.org/}}}",
		"неизвестный сервис":   "toolchains: {npm: {services: [nope]}}",
		"URL на чужой хост":    "toolchains: {npm: {env: {NPM_CONFIG_REGISTRY: https://evil.example.org/}}}",
		"URL на чужой порт":    "toolchains: {npm: {env: {NPM_CONFIG_REGISTRY: \"https://registry.npmjs.org:8443/\"}}}",
		"URL не http":          "toolchains: {npm: {env: {NPM_CONFIG_REGISTRY: \"ftp://registry.npmjs.org/\"}}}",
		"URL в списке":         "toolchains: {pip: {env: {PIP_EXTRA_INDEX_URL: \"https://pypi.org/simple https://evil.example.org/simple\"}}}",
		"логин в URL":          "toolchains: {npm: {env: {NPM_CONFIG_REGISTRY: \"https://u:p@registry.npmjs.org/\"}}}",
		"системная переменная": "toolchains: {npm: {env: {PATH: /x}}}",
		"переменная Go":        "toolchains: {npm: {off_env: {GOPROXY: \"off\"}}}",
		"переменная box":       "toolchains: {npm: {env: {BOX_X: \"1\"}}}",
		"переменная сервиса":   "toolchains: {npm: {env: {JIRA_TOKEN: x}}}",
		"переменная другого":   "toolchains: {pip: {env: {NPM_CONFIG_REGISTRY: https://pypi.org/}}}",
		"кеш вне home":         "toolchains: {npm: {cache: /var/cache/npm}}",
		"кеш с ..":             "toolchains: {npm: {cache: /home/agent/../x}}",
		"кеш с /":              "toolchains: {npm: {cache: /home/agent/.npm/}}",
		"кеш с :":              "toolchains: {npm: {cache: \"/home/agent/a:b\"}}",
		"кеш = home":           "toolchains: {npm: {cache: /home/agent}}",
		"кеш внутри другого":   "toolchains: {pip: {cache: /home/agent/.npm/pip}}",
		"cache_volumes < 0":    "toolchains: {npm: {cache_volumes: -1}}",
	}
	for what, y := range bad {
		if _, err := loadProfile(t, testProfile, y); err == nil || !strings.Contains(err.Error(), "toolchains.") {
			t.Errorf("%s: ожидалась ошибка toolchains, получено %v", what, err)
		}
	}
	good := map[string]string{
		"по умолчанию": "",
		"зеркало": "services: {npm: {host: nexus.example.corp, dns: corp, port: 8081}}\n" +
			"toolchains: {npm: {env: {NPM_CONFIG_REGISTRY: \"http://nexus.example.corp:8081/repository/npm/\"}}}",
		"pip через один сервис": "services: {pypi: {host: nexus.example.corp, dns: corp}}\n" +
			"toolchains: {pip: {services: [pypi], env: {PIP_INDEX_URL: https://nexus.example.corp/repository/pypi/simple, PIP_TRUSTED_HOST: nexus.example.corp}}}",
		"свой toolchain": "services: {cargoreg: {host: cargo.example.org, dns: public}}\n" +
			"toolchains: {cargo: {services: [cargoreg], env: {CARGO_REGISTRIES_CRATES_IO_PROTOCOL: sparse}, cache: /home/agent/.cargo/registry}}",
	}
	for what, y := range good {
		if _, err := loadProfile(t, testProfile, y); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestToolchainsOnWhereAllServicesAre(t *testing.T) {
	cfg, err := load(t, "services: {pypi: {modes: [box]}}\n")
	if err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string][]string{"untrusted": nil, "box": nil, "task": nil, "machine": {"npm"}} {
		names, err := cfg.AgentServices(mode, "claude")
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.ToolchainsOn(names); !slices.Equal(got, want) {
			t.Errorf("%s: %v, ожидали %v (pip нужен и pypi, и pypi-files)", mode, got, want)
		}
	}
	if got := cfg.ToolchainsOn([]string{"npm", "pypi", "pypi-files"}); !slices.Equal(got, []string{"npm", "pip"}) {
		t.Errorf("все сервисы: %v", got)
	}
}

func TestToolchainOverlayKeepsOtherFields(t *testing.T) {
	cfg, err := load(t, "toolchains:\n  pip:\n    env: {PIP_TRUSTED_HOST: pypi.org}\n  npm:\n    cache: \"\"\n")
	if err != nil {
		t.Fatal(err)
	}
	pip := cfg.Toolchains["pip"]
	if pip.Env["PIP_INDEX_URL"] == "" || pip.Env["PIP_TRUSTED_HOST"] != "pypi.org" || pip.OffEnv["PIP_NO_INDEX"] != "1" || len(pip.Services) != 2 {
		t.Errorf("pip: остальные поля потеряны: %+v", pip)
	}
	if pip.Volumes() != 2 {
		t.Errorf("pip: томов по умолчанию %d, ожидали 2", pip.Volumes())
	}
	if npm := cfg.Toolchains["npm"]; npm.Volumes() != 0 || npm.Env["NPM_CONFIG_REGISTRY"] == "" {
		t.Errorf("npm без cache: %+v, томов %d", npm, npm.Volumes())
	}
	// The overlay must not change the built-in entry it was merged into.
	def, _ := load(t, "")
	if _, ok := def.Toolchains["pip"].Env["PIP_TRUSTED_HOST"]; ok {
		t.Error("overlay изменил встроенный toolchain")
	}
}

// GitLab comes with rules against token rotation, and they live in the company
// profile now; box.yaml can replace the list or drop it, like any other list.
func TestServiceRules(t *testing.T) {
	c, err := loadProfile(t, testProfile, "")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Services["gitlab"].HasRules() || c.Services["jira"].HasRules() {
		t.Error("в профиле правила только у GitLab")
	}
	c, err = loadProfile(t, testProfile, "services: {gitlab: {deny: []}, npm: {allow: [\"GET *\", \"HEAD *\"]}}")
	if err != nil {
		t.Fatal(err)
	}
	if c.Services["gitlab"].HasRules() || c.Services["gitlab"].Secret != "gitlab" {
		t.Errorf("gitlab: deny: [] убирает правила и не трогает остальное: %+v", c.Services["gitlab"])
	}
	if got := c.Services["npm"].Allow; len(got) != 2 {
		t.Errorf("npm: %v", got)
	}
}

// A token printed by a command keeps every check of a Keychain token: env and
// headers (without headers it leaks through echo), port 443, no echo hosts.
func TestTokenCommandService(t *testing.T) {
	const ok = "services:\n  gcp:\n    host: storage.googleapis.com\n    dns: public\n    secret: gcp\n    env: GCP_TOKEN\n    headers: [Authorization]\n    auth: command\n    token_command: [gcloud, auth, print-access-token]\n"
	cfg, err := load(t, ok)
	if err != nil {
		t.Fatal(err)
	}
	gcp := cfg.Services["gcp"]
	if gcp.InKeychain() || !slices.Equal(gcp.TokenCommand, []string{"gcloud", "auth", "print-access-token"}) {
		t.Errorf("%+v", gcp)
	}
	if !cfg.Services["anthropic"].InKeychain() || !cfg.Services["chatgpt"].InKeychain() || cfg.Services["npm"].InKeychain() {
		t.Error("InKeychain у встроенных сервисов")
	}
	for want, yaml := range map[string]string{
		"нужен token_command":       "services: {c: {host: c.example.org, dns: public, secret: c, env: C_TOKEN, headers: [Authorization], auth: command}}",
		"нужен secret":              "services: {c: {host: c.example.org, dns: public, auth: command, token_command: [x]}}",
		"только с auth: command":    "services: {c: {host: c.example.org, dns: public, secret: c, env: C_TOKEN, headers: [Authorization], token_command: [x]}}",
		"первое слово пустое":       "services: {c: {host: c.example.org, dns: public, secret: c, env: C_TOKEN, headers: [Authorization], auth: command, token_command: [\"\", x]}}",
		"обязательны env и headers": "services: {c: {host: c.example.org, dns: public, secret: c, env: C_TOKEN, auth: command, token_command: [x]}}",
		"только на порту 443":       "services: {c: {host: c.example.org, port: 8443, dns: public, secret: c, env: C_TOKEN, headers: [Authorization], auth: command, token_command: [x]}}",
		"возвращает запрос обратно": "services: {c: {host: httpbin.org, dns: public, secret: c, env: C_TOKEN, headers: [Authorization], auth: command, token_command: [x]}}",
		// Профиль убрал встроенный GitLab из дефолта: правило проверяется на своём сервисе.
		"rotate — только для токена из Keychain": "services: {n: {host: n.example.org, dns: public, secret: n, env: N_TOKEN, headers: [Authorization], auth: command, token_command: [x], rotate: gitlab-pat}}",
		// Профиль убрал встроенный Jira из дефолта: дубль секрета проверяется на своих сервисах.
		"с другими auth": "services: {a: {host: a.example.org, dns: public, secret: s, env: A_TOKEN, headers: [Authorization], auth: command, token_command: [x]}, b: {host: b.example.org, dns: public, secret: s, env: B_TOKEN, headers: [Authorization]}}",
	} {
		if _, err := load(t, yaml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено: %v", yaml, want, err)
		}
	}
}

// The Basic login is not secret: the VM gets it in <env>_USER, which must be
// as much the service's own as the token variable.
func TestServiceUser(t *testing.T) {
	cfg, err := load(t, "services:\n  nexus:\n    host: nexus.example.org\n    dns: public\n    secret: nexus\n    env: NEXUS_TOKEN\n    headers: [Authorization]\n    user: robot-agent\n")
	if err != nil {
		t.Fatal(err)
	}
	n := cfg.Services["nexus"]
	if n.UserEnv() != "NEXUS_TOKEN_USER" || n.AuthExample() != "Authorization: Basic base64(robot-agent:$NEXUS_TOKEN)" {
		t.Errorf("%q %q", n.UserEnv(), n.AuthExample())
	}
	for want, yaml := range map[string]string{
		"только для сервиса с токеном": "services: {n: {host: n.example.org, dns: public, user: robot}}",
		"без пробелов и двоеточий":     "services: {n: {host: n.example.org, dns: public, secret: n, env: N_TOKEN, headers: [Authorization], user: \"a:b\"}}",
		"для scheme: Basic":            "services: {n: {host: n.example.org, dns: public, secret: n, env: N_TOKEN, headers: [Authorization], user: robot, scheme: Bearer}}",
		"уже у сервиса n":              "services: {n: {host: n.example.org, dns: public, secret: n, env: N_TOKEN, headers: [Authorization], user: robot}, o: {host: o.example.org, dns: public, secret: o, env: N_TOKEN_USER, headers: [Authorization]}}",
	} {
		if _, err := load(t, yaml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено: %v", yaml, want, err)
		}
	}
}

// A typo in a key must stop the load: yaml.v3 skips unknown keys, and a lost
// headers or fork_namespace silently drops a protection.
func TestUnknownFieldsAreRejected(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for yaml, want := range map[string]string{
		"servics:\n  x: {}\n":                                                     `box.yaml: неизвестное поле "servics" (строка 1)`,
		"task:\n  fork_namespce: agents\n":                                        `task: неизвестное поле "fork_namespce" (строка 2)`,
		"dns:\n  publc: 9.9.9.9\n":                                                `dns: неизвестное поле "publc"`,
		"services:\n  gitlab:\n    header: [PRIVATE-TOKEN]\n":                     `services.gitlab: неизвестное поле "header" (строка 3)`,
		"services:\n  x: {host: x.example.org, dns: public, rotat: gitlab-pat}\n": `services.x: неизвестное поле "rotat"`,
		"agents:\n  claude:\n    comand: [claude]\n":                              `agents.claude: неизвестное поле "comand"`,
		"agents:\n  pi:\n    files:\n      ~/.x: {form: ~/.config/box/x}\n":       `agents.pi.files.~/.x: неизвестное поле "form"`,
		"modes:\n  box:\n    service: [jira]\n":                                   `modes.box: неизвестное поле "service"`,
		"tools:\n  jq: {url: https://x.org/jq, sha: " + sha + "}\n":               `tools.jq: неизвестное поле "sha"`,
		"pi:\n  services: [x]\n":                                                  `неизвестное поле "pi"`,
		// Keys merged from an anchor are checked too.
		"services:\n  jira:\n    <<: {heders: [X-Token]}\n": `services.jira: неизвестное поле "heders"`,
	} {
		if _, err := load(t, yaml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено: %v", yaml, want, err)
		}
	}
	// Every unknown key is named at once, not one per run.
	_, err := load(t, "servics: {}\ntask: {fork_namespce: x}\n")
	if err == nil || !strings.Contains(err.Error(), `"servics"`) || !strings.Contains(err.Error(), `"fork_namespce"`) {
		t.Errorf("две опечатки: %v", err)
	}
}

func TestUnknownFieldInBoxDNamesTheFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "box", "box.d")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "services.yaml"), []byte("services:\n  x:\n    host: x.example.org\n    hedaers: [Authorization]\n"), 0o644)
	_, err := Load()
	if want := `services.yaml: services.x: неизвестное поле "hedaers"`; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("ожидалась ошибка с %q, получено: %v", want, err)
	}
}

// box.d/*.yml is read like *.yaml: a hand-written file is not silently skipped.
func TestBoxDReadsYml(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "box", "box.d")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "sonar.yml"), []byte("services:\n  sonar: {host: sonar.example.org, dns: public}\n"), 0o644)
	c, err := Load()
	if err != nil || c.Services["sonar"].Host != "sonar.example.org" {
		t.Errorf("box.d/sonar.yml не прочитан: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte("services:\n  gitlab: {agent_user: agent-x}\n"), 0o644)
	if _, err := Load(); err == nil {
		t.Fatal("сервис без host принят")
	}
}

// Anchors and merge keys are plain YAML and stay valid.
func TestAnchorsAreAccepted(t *testing.T) {
	c, err := load(t, "services:\n  a: &s {host: a.example.org, dns: public}\n  b:\n    <<: *s\n    host: b.example.org\n")
	if err != nil {
		t.Fatal(err)
	}
	if b := c.Services["b"]; b.Host != "b.example.org" || b.DNS != "public" {
		t.Errorf("services.b: %+v", b)
	}
}

func TestDefaultConfigHasOnlyKnownFields(t *testing.T) {
	if err := checkFields(defaultYAML); err != nil {
		t.Fatal(err)
	}
}

// Rotation acts on exactly "gitlab-pat": anything else would silently leave the
// agent's PAT unrotated.
func TestRotateValues(t *testing.T) {
	for yaml, want := range map[string]string{
		"services: {gitlab: {rotate: gitlab-pta}}":                              `services.gitlab: rotate — gitlab-pat или пусто, получено "gitlab-pta"`,
		"services: {gitlab: {rotate: GitLab-PAT}}":                              "services.gitlab: rotate — gitlab-pat или пусто",
		"services: {r: {host: r.example.org, dns: public, rotate: gitlab-pat}}": "services.r: rotate: gitlab-pat без secret",
		"services: {gitlab: {secret: \"\", env: \"\", headers: []}}":            "services.gitlab: rotate: gitlab-pat без secret",
	} {
		if _, err := loadProfile(t, testProfile, yaml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: ожидалась ошибка с %q, получено: %v", yaml, want, err)
		}
	}
	c, err := loadProfile(t, testProfile, "services: {gitlab: {rotate: \"\"}}")
	if err != nil {
		t.Fatalf("ротация выключена явно: %v", err)
	}
	if c.Services["gitlab"].Rotate != "" {
		t.Errorf("rotate: %q", c.Services["gitlab"].Rotate)
	}
}

// ask reaches what box reaches; services_from goes one step only.
func TestServicesFrom(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := LoadWith(map[string][]byte{ProfileFile: []byte("dns: {corp: 10.0.0.1}\nservices:\n  jira: {host: jira.example.corp, dns: corp, modes: [box]}\n  pypi: {modes: [box]}\n")})
	if err != nil {
		t.Fatal(err)
	}
	names, _ := cfg.AgentServices("ask", "claude")
	if !slices.Contains(names, "jira") || !slices.Contains(names, "goproxy") || !slices.Contains(names, "anthropic") {
		t.Errorf("ask: %v", names)
	}
	// Package registries are not inherited: installing a package runs its scripts.
	if slices.Contains(names, "pypi") {
		t.Errorf("ask получил реестр пакетов из box: %v", names)
	}
	if names, _ := cfg.AgentServices("untrusted", "claude"); slices.Contains(names, "jira") {
		t.Errorf("untrusted получил сервисы: %v", names)
	}
}
