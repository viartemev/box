package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"box/internal/config"
	"box/internal/keychain"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	installRepoProfile(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestNewAgent(t *testing.T) {
	cfg := testConfig(t)
	cfg.Services["openai"] = config.Service{Host: "api.openai.com", DNS: "public", Secret: "openai", Env: "OPENAI_API_KEY", Headers: []string{"Authorization"}}
	a, dockerfile, err := newAgent("opencode", agentSpec{
		npm: "opencode-ai@1.2.3", llm: "openai", command: "opencode --yolo",
		taskCommand: "opencode run {prompt}", instructions: "~/.config/opencode/AGENTS.md",
	}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if a.Image != "box-opencode:latest" || a.Build != "~/.config/box/agents/opencode" || a.LLM != "openai" ||
		!slices.Equal(a.Command, []string{"opencode", "--yolo"}) || !slices.Equal(a.TaskCommand, []string{"opencode", "run", "{prompt}"}) {
		t.Errorf("агент: %+v", a)
	}
	// ensureImage looks for the image in msb, not in Docker: that is what triggers a rebuild.
	if !strings.Contains(dockerfile, "FROM ${BASE}") || !strings.Contains(dockerfile, `"opencode-ai@1.2.3"`) ||
		!strings.Contains(dockerfile, "msb image rm box-opencode:latest") {
		t.Errorf("Dockerfile:\n%s", dockerfile)
	}
	for name, spec := range map[string]agentSpec{
		"Bad":    {npm: "x", llm: "openai"},
		"claude": {npm: "x", llm: "openai"},                                             // taken
		"a1":     {npm: "x; rm -rf /", llm: "openai"},                                   // not a package
		"a2":     {npm: "x", llm: "nope"},                                               // no service
		"a3":     {npm: "x", llm: "chatgpt"},                                            // subscription of another agent
		"a4":     {npm: "x", llm: "openai", command: "x $(id)"},                         // shell
		"a5":     {npm: "x", llm: "openai", taskCommand: "x run"},                       // no {prompt}
		"a7":     {npm: "x", llm: "openai", command: "x", taskCommand: "x {prompt} &&"}, // shell
		"a8":     {npm: "x", llm: "openai", env: []string{"NOVALUE"}},
		"a9":     {npm: "x", llm: "openai", env: []string{"=v"}},
		"a10":    {npm: "x", llm: "openai", env: []string{"A=1", "A=2"}},
	} {
		if _, _, err := newAgent(name, spec, cfg); err == nil {
			t.Errorf("%s %+v: принято", name, spec)
		}
	}
}

func TestNewAgentSources(t *testing.T) {
	cfg := testConfig(t)
	cfg.Services["openai"] = config.Service{Host: "api.openai.com", DNS: "public", Secret: "openai", Env: "OPENAI_API_KEY", Headers: []string{"Authorization"}}
	digest := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name string
		spec agentSpec
		want []string
		not  []string
	}{
		{"aider", agentSpec{pip: "aider-chat[browser]==0.86.1", command: "aider --yes", taskCommand: "aider --message {prompt}"}, []string{
			`python3 -m venv /opt/aider`,
			`/opt/aider/bin/pip install --no-cache-dir --disable-pip-version-check "aider-chat[browser]==0.86.1"`,
			`ln -s /opt/aider/bin/aider /usr/local/bin/aider`,
			`python3-venv`,
		}, []string{"ln -s /opt/aider/bin/aider /usr/local/bin/aider \\\n && test -x /opt/aider/bin/aider"}}, // linked once
		{"jq", agentSpec{binary: "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-arm64", sha256: strings.ToUpper(digest)}, []string{
			`curl -fsSL --proto '=https' --retry 3 -o /tmp/box-agent.download "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-arm64"`,
			`echo "` + digest + `  /tmp/box-agent.download" | sha256sum -c -`,
			`install -m 0755 /tmp/box-agent.download /usr/local/bin/jq`,
		}, []string{"tar ", "unzip", "ADD"}},
		{"goose", agentSpec{binary: "https://example.com/goose-aarch64-unknown-linux-gnu.tar.gz", sha256: digest}, []string{
			`tar -xzf /tmp/box-agent.download -C /tmp/box-agent`,
			`find /tmp/box-agent -type f -name goose`,
			`install -m 0755 "$f" /usr/local/bin/goose`,
		}, []string{"unzip"}},
		{"crush", agentSpec{binary: "https://example.com/crush_Linux_arm64.zip?x=1", sha256: digest, bin: "crush_Linux_arm64/crush", command: "crush --yolo"}, []string{
			`apt-get install -y --no-install-recommends unzip`,
			`unzip -q /tmp/box-agent.download -d /tmp/box-agent`,
			`install -m 0755 /tmp/box-agent/crush_Linux_arm64/crush /usr/local/bin/crush`,
		}, []string{"find "}},
	} {
		c.spec.llm = "openai"
		a, dockerfile, err := newAgent(c.name, c.spec, cfg)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if a.Build != "~/.config/box/agents/"+c.name || !strings.Contains(dockerfile, "FROM ${BASE}") || !onBoxBase(dockerfile) {
			t.Errorf("%s: build %s, Dockerfile:\n%s", c.name, a.Build, dockerfile)
		}
		for _, w := range c.want {
			if !strings.Contains(dockerfile, w) {
				t.Errorf("%s: нет %q в Dockerfile:\n%s", c.name, w, dockerfile)
			}
		}
		for _, w := range c.not {
			if strings.Contains(dockerfile, w) {
				t.Errorf("%s: лишнее %q в Dockerfile:\n%s", c.name, w, dockerfile)
			}
		}
	}

	bin := "https://example.com/agent"
	for what, spec := range map[string]agentSpec{
		"нет источника":                {},
		"npm и pip":                    {npm: "x", pip: "x"},
		"pip и binary":                 {pip: "x", binary: bin, sha256: digest},
		"binary и dockerfile":          {binary: bin, sha256: digest, dockerfile: t.TempDir()},
		"sha256 без binary":            {npm: "x", sha256: digest},
		"bin без binary":               {pip: "x", bin: "x"},
		"pip: shell":                   {pip: "x; id"},
		"pip: не ==":                   {pip: "x>=1"},
		"pip: команда — путь":          {pip: "x", command: "/opt/x/bin/x"},
		"binary: http":                 {binary: "http://example.com/agent", sha256: digest},
		"binary: $ в адресе":           {binary: "https://example.com/$(id)", sha256: digest},
		"binary: кавычка":              {binary: `https://example.com/a"b`, sha256: digest},
		"binary: логин в адресе":       {binary: "https://u:p@example.com/agent", sha256: digest},
		"binary: без sha256":           {binary: bin},
		"binary: короткий sha256":      {binary: bin, sha256: "abc"},
		"binary: bin не для бинарника": {binary: bin, sha256: digest, bin: "x"},
		"binary: bin с ..":             {binary: bin + ".tar.gz", sha256: digest, bin: "../x"},
		"binary: bin абсолютный":       {binary: bin + ".tar.gz", sha256: digest, bin: "/x"},
		"binary: команда — путь":       {binary: bin, sha256: digest, command: "./agent"},
		"binary: пустая команда":       {binary: bin, sha256: digest, command: " "},
		"binary: .tar.bz2":             {binary: bin + ".tar.bz2", sha256: digest},
		"binary: .tar.xz":              {binary: bin + ".tar.xz", sha256: digest},
		"binary: .deb":                 {binary: bin + ".deb", sha256: digest},
		"dockerfile: нет папки":        {dockerfile: filepath.Join(t.TempDir(), "nope")},
		"dockerfile: папка без файла":  {dockerfile: t.TempDir()},
	} {
		spec.llm = "openai"
		if _, _, err := newAgent("agent", spec, cfg); err == nil {
			t.Errorf("%s: принято", what)
		}
	}
}

func TestOnBoxBase(t *testing.T) {
	for dockerfile, want := range map[string]bool{
		"ARG BASE=box-base:latest\nFROM ${BASE}\nRUN x\n":                                  true,
		"FROM box-base:latest\n":                                                           true,
		"# syntax\nFROM --platform=linux/arm64 $BASE\n":                                    true,
		"FROM golang:1.26 AS build\nRUN go build\nFROM ${BASE}\nCOPY --from=build /x /x\n": true,
		"FROM ${BASE} AS agent\nRUN x\nFROM agent\n":                                       true,
		"FROM ${BASE}\nFROM debian:bookworm\n":                                             false,
		"FROM node:22\n":                                                                   false,
		"":                                                                                 false,
	} {
		if got := onBoxBase(dockerfile); got != want {
			t.Errorf("%q: %v", dockerfile, got)
		}
	}
}

// --dockerfile points the agent at the person's directory: box neither copies
// it nor removes it with box agents rm.
func TestAgentsAddDockerfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := updateServices(servicesFile(), func(u userServices) error {
		u.Services["openai"] = config.Service{Host: "api.openai.com", DNS: "public", Secret: "openai", Env: "OPENAI_API_KEY", Headers: []string{"Authorization"}, Description: "OpenAI"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "src", "my-agent")
	os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM node:22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := agentsAdd([]string{"mine", "--dockerfile", "~/src/my-agent", "--llm", "openai"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Agents["mine"]; a.Build != dir || a.Image != "box-mine:latest" {
		t.Errorf("агент: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(agentsDir(), "mine")); !os.IsNotExist(err) {
		t.Error("папка с Dockerfile скопирована в agents/")
	}
	if err := agentsRemove("mine"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Dockerfile")); err != nil {
		t.Error("box agents rm удалил свою папку агента:", err)
	}
}

func TestAgentsAddWritesValidConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := updateServices(servicesFile(), func(u userServices) error {
		u.Services["openai"] = config.Service{Host: "api.openai.com", DNS: "public", Secret: "openai", Env: "OPENAI_API_KEY", Headers: []string{"Authorization"}, Description: "OpenAI"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := agentsAdd([]string{"opencode", "--npm", "opencode-ai", "--llm", "openai", "--instructions", "~/.config/opencode/AGENTS.md",
		"--command", "opencode --yolo", "--task-command", "opencode run {prompt}", "--description", "OpenCode",
		"--env", "OPENAI_BASE_URL=https://llm.example.corp/v1", "--env", "OPENCODE_FLAGS=a=b c"}); err != nil {
		t.Fatal(err)
	}
	if err := agentsDefault("opencode"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Agents["opencode"]
	if cfg.DefaultAgent != "opencode" || a.Image != "box-opencode:latest" || a.LLM != "openai" {
		t.Errorf("конфиг: default=%s %+v", cfg.DefaultAgent, a)
	}
	if !maps.Equal(a.Env, map[string]string{"OPENAI_BASE_URL": "https://llm.example.corp/v1", "OPENCODE_FLAGS": "a=b c"}) {
		t.Errorf("env: %v", a.Env)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "box", "agents", "opencode", "Dockerfile")); err != nil {
		t.Error(err)
	}
	names, _ := cfg.AgentServices("untrusted", "opencode")
	if !slices.Equal(names, []string{"openai"}) {
		t.Errorf("ask: сервисы %v", names)
	}
	// The instructions path is checked by the config itself, when the agent is written.
	if err := agentsAdd([]string{"bad", "--npm", "x", "--llm", "openai", "--instructions", "/etc/profile"}); err == nil {
		t.Error("инструкции вне ~ приняты")
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "box", "agents", "bad")); !os.IsNotExist(err) {
		t.Error("после отказа остался Dockerfile")
	}
	// Variables are checked by the config too: a taken name leaves nothing behind.
	for _, kv := range []string{"PATH=/x", "OPENAI_API_KEY=x", "BOX_MODE=x"} {
		if err := agentsAdd([]string{"bad", "--npm", "x", "--llm", "openai", "--env", kv}); err == nil {
			t.Errorf("--env %s принято", kv)
		}
		if _, err := os.Stat(filepath.Join(home, ".config", "box", "agents", "bad")); !os.IsNotExist(err) {
			t.Errorf("--env %s: после отказа остался Dockerfile", kv)
		}
	}
	if err := agentsRemove("opencode"); err != nil {
		t.Fatal(err)
	}
	cfg, _ = config.Load()
	if _, ok := cfg.Agents["opencode"]; ok || cfg.DefaultAgent != "claude" {
		t.Errorf("после rm: default=%s", cfg.DefaultAgent)
	}
	if err := agentsRemove("claude"); err == nil {
		t.Error("встроенный агент убран через rm")
	}
}

func tarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func TestInstallTool(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	archive := tarGz(t, map[string]string{"jira_1.7.0_linux_arm64/README.md": "x", "jira_1.7.0_linux_arm64/bin/jira": "JIRA-BINARY"})
	client := fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jira.tar.gz":
			w.Write(archive)
		case "/yq":
			w.Write([]byte("YQ-BINARY"))
		default:
			http.NotFound(w, r)
		}
	}))

	bad := config.Tool{URL: fakeURL + "/jira.tar.gz", SHA256: strings.Repeat("0", 64)}
	if err := installTool("jira", bad, client); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("неверный sha256: %v", err)
	}
	if entries, _ := os.ReadDir(toolsBin()); len(entries) != 0 {
		t.Fatalf("после неверного sha256 в папке инструментов что-то есть: %v", entries)
	}
	if err := installTool("jira", config.Tool{URL: fakeURL + "/jira.tar.gz", SHA256: sum(archive)}, client); err != nil {
		t.Fatal(err)
	}
	if err := installTool("yq", config.Tool{URL: fakeURL + "/yq", SHA256: sum([]byte("YQ-BINARY"))}, client); err != nil {
		t.Fatal(err)
	}
	if err := installTool("other", config.Tool{URL: fakeURL + "/jira.tar.gz", SHA256: sum(archive)}, client); err == nil {
		t.Error("в архиве нет other, но установлено")
	}
	for name, want := range map[string]string{"jira": "JIRA-BINARY", "yq": "YQ-BINARY"} {
		p := filepath.Join(toolsBin(), name)
		data, err := os.ReadFile(p)
		if err != nil || string(data) != want {
			t.Errorf("%s: %q %v", name, data, err)
		}
		if fi, _ := os.Stat(p); fi == nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("%s: не исполняемый", name)
		}
	}
	if entries, _ := os.ReadDir(toolsBin()); len(entries) != 2 {
		t.Errorf("временные файлы остались: %v", entries)
	}
}

type memStore map[string]string

func (m memStore) Get(n string) (string, error) {
	if v, ok := m[n]; ok {
		return v, nil
	}
	return "", keychain.ErrNotFound
}
func (m memStore) Set(n, v string) error { m[n] = v; return nil }

func codexLogin(t *testing.T) string {
	t.Helper()
	jwt := func(claims map[string]any) string {
		p, _ := json.Marshal(claims)
		return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(p) + ".c2ln"
	}
	data, _ := json.Marshal(map[string]string{
		"id_token":      jwt(map[string]any{"email": "a@b.c"}),
		"access_token":  jwt(map[string]any{"exp": time.Now().Add(72 * time.Hour).Unix()}),
		"refresh_token": "refresh",
		"account_id":    "acc",
	})
	return string(data)
}

// The session asks the auth driver for the LLM token of a subscription; the
// core knows the scheme only by the service's auth field.
func TestAuthSecretsUsesDrivers(t *testing.T) {
	cfg := testConfig(t)
	names, _ := cfg.AgentServices("box", "codex")
	required := func(n string) bool { return n == "chatgpt" }

	var env []string
	if _, err := authSecrets(cfg, names, required, &env, memStore{}); err == nil || !strings.Contains(err.Error(), "box login codex") {
		t.Errorf("без входа: %v", err)
	}
	store := memStore{"codex": codexLogin(t), "gitlab": "glpat"}
	secrets, err := authSecrets(cfg, names, required, &env, store)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := secrets("codex"); !strings.HasPrefix(v, "eyJ") {
		t.Errorf("codex: должен быть access-токен, а не JSON входа: %q", v)
	}
	if v, _ := secrets("gitlab"); v != "glpat" {
		t.Errorf("gitlab: %q", v)
	}
	if !slices.Contains(env, "BOX_CODEX_ACCOUNT_ID=acc") {
		t.Errorf("переменные драйвера: %v", env)
	}
	// A machine runs every agent: a missing subscription is skipped, not fatal.
	machine, _ := cfg.MachineServices()
	env = nil
	if _, err := authSecrets(cfg, machine, func(string) bool { return false }, &env, memStore{}); err != nil || len(env) != 0 {
		t.Errorf("машина без входа Codex: %v %v", err, env)
	}
}

func TestChooseAgent(t *testing.T) {
	cfg := testConfig(t)
	states := func(m map[string]agentState) func(string) agentState {
		return func(n string) agentState { return m[n] }
	}
	never := func(q string) string { t.Fatalf("вопрос не нужен: %s", q); return "" }

	// The default has a login: nothing is asked.
	if got, save := chooseAgent(cfg, "claude", states(map[string]agentState{"claude": {ready: true}}), never); got != "claude" || save {
		t.Errorf("got %s %v", got, save)
	}
	// Only Codex is logged in: one question, the answer becomes the default.
	only := states(map[string]agentState{"codex": {ready: true}})
	if got, save := chooseAgent(cfg, "claude", only, func(q string) string {
		if !strings.Contains(q, "У claude нет входа, а у codex есть") {
			t.Errorf("вопрос: %s", q)
		}
		return ""
	}); got != "codex" || !save {
		t.Errorf("got %s %v", got, save)
	}
	if got, save := chooseAgent(cfg, "claude", only, func(string) string { return "n" }); got != "claude" || save {
		t.Errorf("отказ: got %s %v", got, save)
	}
	// Nothing is logged in, Codex has a login on this Mac: it is suggested.
	onMac := states(map[string]agentState{"codex": {onMac: true}})
	var asked string
	got, save := chooseAgent(cfg, "claude", onMac, func(q string) string { asked = q; return "" })
	if got != "codex" || !save {
		t.Errorf("got %s %v", got, save)
	}
	for _, want := range []string{"1) claude", "подписка Claude Pro/Max", "2) codex", "найден вход на этом Mac", "Номер [2]"} {
		if !strings.Contains(asked, want) {
			t.Errorf("нет %q в:\n%s", want, asked)
		}
	}
	if got, _ := chooseAgent(cfg, "claude", onMac, func(string) string { return "3" }); got != "pi" {
		t.Errorf("номер 3: %s", got)
	}
	if got, save := chooseAgent(cfg, "claude", onMac, func(string) string { return "9" }); got != "claude" || save {
		t.Errorf("неверный номер: %s %v", got, save)
	}
	// Nothing anywhere: the default is suggested.
	chooseAgent(cfg, "claude", states(nil), func(q string) string { asked = q; return "" })
	if !strings.Contains(asked, "Номер [1]") {
		t.Errorf("без входа предлагается агент по умолчанию:\n%s", asked)
	}
}

// An agent added with box agents add is not in the bb machine image: its LLM
// key must stay out of the machine.
func TestMachineGetsOnlyImageAgents(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := updateServices(servicesFile(), func(u userServices) error {
		u.Services["openai"] = config.Service{Host: "api.openai.com", DNS: "public", Secret: "openai", Env: "OPENAI_API_KEY", Headers: []string{"Authorization"}, Description: "LLM"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := agentsAdd([]string{"opencode", "--npm", "opencode-ai", "--llm", "openai"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	names, err := cfg.MachineServices()
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(names, "openai") || !slices.Contains(names, "chatgpt") || !slices.Contains(names, "anthropic") {
		t.Errorf("сервисы машины: %v", names)
	}
}

// A default_agent edited in box.yaml loses to box.d/agents.yaml: box agents
// default and box agents say so instead of leaving the edit without effect.
func TestDefaultAgentOverrideIsVisible(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	user := filepath.Join(config.Dir(), "box.yaml")
	os.MkdirAll(config.Dir(), 0o755)
	os.WriteFile(user, []byte("default_agent: codex\n"), 0o644)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := defaultAgentSource(cfg); got != "из "+user {
		t.Errorf("источник: %q", got)
	}
	if err := agentsDefault("pi"); err != nil {
		t.Fatal(err)
	}
	if cfg, err = config.Load(); err != nil {
		t.Fatal(err)
	}
	if got, want := defaultAgentSource(cfg), "из "+agentsFile()+" (перекрывает "+user+")"; cfg.DefaultAgent != "pi" || got != want {
		t.Errorf("после agents default: %s, %q, want %q", cfg.DefaultAgent, got, want)
	}
	w := defaultAgentWarnings(cfg.DefaultAgentFrom, agentsFile())
	if len(w) != 1 || !strings.Contains(w[0], user) || !strings.Contains(w[0], "не действует") {
		t.Errorf("предупреждения: %q", w)
	}
	later := filepath.Join(config.Dir(), "box.d", "zz.yaml")
	if w := defaultAgentWarnings([]string{agentsFile(), later}, agentsFile()); len(w) != 1 || !strings.Contains(w[0], "не подействует") {
		t.Errorf("файл box.d после agents.yaml: %q", w)
	}
	if w := defaultAgentWarnings([]string{agentsFile()}, agentsFile()); len(w) != 0 {
		t.Errorf("только agents.yaml: %q", w)
	}
	if got := defaultAgentSource(testConfig(t)); got != "встроенное значение" {
		t.Errorf("без файлов: %q", got)
	}
}

// A token from a host command needs no login: the agent is ready, and the
// session gets what the command printed, never a Keychain entry of that name.
func TestAuthSecretsTokenCommand(t *testing.T) {
	cfg := testConfig(t)
	svc := func(name, cmd string) config.Service {
		return config.Service{Host: name + ".example.org", DNS: "public", Secret: name, Env: strings.ToUpper(name) + "_TOKEN",
			Headers: []string{"Authorization"}, Auth: "command", TokenCommand: []string{"sh", "-c", cmd}}
	}
	cfg.Services["gcp"] = svc("gcp", "echo gcp-tok")
	cfg.Services["bad"] = svc("bad", "echo not logged in >&2; exit 1")
	store := memStore{"bad": "stale-keychain-value"}
	var env []string
	secrets, err := authSecrets(cfg, []string{"gcp", "bad"}, func(string) bool { return false }, &env, store)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := secrets("gcp"); v != "gcp-tok" || err != nil {
		t.Errorf("gcp: %q %v", v, err)
	}
	// A failed command leaves the service without a token, as a missing Keychain entry does.
	if v, err := secrets("bad"); v != "" || !errors.Is(err, keychain.ErrNotFound) {
		t.Errorf("bad: %q %v", v, err)
	}
	// The agent's LLM must work: its failing command stops the session.
	if _, err := authSecrets(cfg, []string{"bad"}, func(string) bool { return true }, &env, store); err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Errorf("LLM без токена: %v", err)
	}

	anthropic := cfg.Services["anthropic"]
	anthropic.Auth, anthropic.TokenCommand = "command", []string{"sh", "-c", "echo k"}
	cfg.Services["anthropic"] = anthropic
	if !loginState(cfg, "claude").ready || ensureLogin(cfg, "claude") != nil {
		t.Error("агент с токеном от команды не готов")
	}
}

// The config load refuses unknown keys: what box tools add writes must pass it.
func TestToolsFileLoads(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	installRepoProfile(t)
	jq := config.Tool{URL: "https://x.example.org/jq.tar.gz", SHA256: strings.Repeat("a", 64), Bin: "jq-1.7/jq",
		Description: "jq", Services: []string{"github"}}
	if _, err := updateTools(func(u *userTools) error { u.Tools["jq"] = jq; return nil }); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Tools["jq"]; got.Bin != jq.Bin || !slices.Equal(got.Services, jq.Services) {
		t.Errorf("tools.jq: %+v", got)
	}
}

// pi with providers of its own starts without the Claude subscription: a login
// for any of its LLMs will do, and none of them stops the session by its absence.
func TestPiReadyWithProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Services["pi-open"] = config.Service{Host: "llm.example.org", DNS: "public"} // keyless
	pi := cfg.Agents["pi"]
	pi.Providers = []string{"pi-open"}
	cfg.Agents["pi"] = pi
	if !loginState(cfg, "pi").ready || ensureLogin(cfg, "pi") != nil {
		t.Error("pi со своим провайдером требует вход claude")
	}
	if pi.Requires("anthropic-pi") || pi.Requires("pi-open") {
		t.Error("у pi с провайдерами ни один LLM не обязателен по отдельности")
	}
	if !cfg.Agents["claude"].Requires("anthropic") || cfg.Agents["claude"].Requires("pi-open") {
		t.Error("агенту без провайдеров нужен его LLM, и только он")
	}
}
