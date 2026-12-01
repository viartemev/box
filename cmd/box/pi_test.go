package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"box/internal/config"
)

const hostModels = `{
  "$schema": "https://pi.dev/schemas/models.schema.json",
  "providers": {
    "experientiallabs": {
      "name": "Experiential Labs",
      "baseUrl": "https://api.experientiallabs.ai/v1",
      "api": "openai-completions",
      "apiKey": "LITERAL-KEY-must-not-leak-0123456789",
      "models": [{"id": "deepseek-v4.1-flash-1017", "name": "DeepSeek", "contextWindow": 1048576}]
    },
    "claudeish": {"baseUrl": "https://llm.example.org/anthropic", "api": "anthropic-messages", "apiKey": "$HOST_ENV_KEY", "models": [{"id": "m"}]},
    "cmdkey": {"baseUrl": "https://cmd.example.org/v1", "apiKey": "!pass show cmd", "models": [{"id": "m"}]},
    "catkey": {"baseUrl": "https://cat.example.org/v1", "apiKey": "!cat ~/.pi/agent/secrets/cat.key", "models": [{"id": "m"}]},
    "keyless": {"baseUrl": "https://open.example.org/v1", "models": [{"id": "m"}]},
    "local": {"baseUrl": "http://localhost:11434/v1", "apiKey": "ollama", "models": [{"id": "m"}]},
    "byip": {"baseUrl": "https://10.1.2.3/v1", "apiKey": "x", "models": [{"id": "m"}]},
    "override": {"models": [{"id": "m"}]},
    "withheaders": {"baseUrl": "https://h.example.org/v1", "apiKey": "k", "headers": {"x-secret": "HEADER-SECRET-9876"}, "models": [{"id": "m"}]}
  }
}`

func publicNet(string) (piNet, error) { return piNet{DNS: "public"}, nil }

// fakeProbe answers for the hosts in nets instead of DNS and TLS; other hosts fail.
func fakeProbe(t *testing.T, nets map[string]piNet) {
	old := probePiHost
	t.Cleanup(func() { probePiHost = old })
	probePiHost = func(_ *config.Config, host string) (piNet, error) {
		if n, ok := nets[host]; ok {
			return n, nil
		}
		return piNet{}, errors.New("имя не находят ни публичные DNS, ни корпоративный")
	}
}

func TestPiImportKeepsKeysOut(t *testing.T) {
	res, err := buildPiImport([]byte(hostModels), publicNet)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"LITERAL-KEY-must-not-leak", "HEADER-SECRET", "pass show", "HOST_ENV_KEY"} {
		if strings.Contains(string(res.Models), leak) || strings.Contains(string(res.YAML), leak) {
			t.Errorf("в файлах для VM/конфиге осталось %q", leak)
		}
	}
	if !strings.Contains(string(res.Models), `"apiKey": "$BOX_PI_EXPERIENTIALLABS_KEY"`) {
		t.Errorf("apiKey не заменён ссылкой:\n%s", res.Models)
	}
	// The literal key is only handed to the caller, for --store-keys.
	for _, p := range res.Providers {
		if p.ID == "catkey" && (p.KeyFile == "" || p.Key != "") {
			t.Errorf("!cat-ключ: KeyFile=%q Key=%q", p.KeyFile, p.Key)
		}
	}
	var got *piProvider
	for i, p := range res.Providers {
		if p.ID == "experientiallabs" {
			got = &res.Providers[i]
		}
	}
	if got == nil || got.Key != "LITERAL-KEY-must-not-leak-0123456789" || got.Service != "pi-experientiallabs" || got.Host != "api.experientiallabs.ai" {
		t.Fatalf("провайдер: %+v", got)
	}
}

func TestPiImportServices(t *testing.T) {
	res, err := buildPiImport([]byte(hostModels), publicNet)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Agents map[string]struct {
			Providers []string
			Files     map[string]struct{ From, Check string }
		}
		Services map[string]struct {
			Host    string
			DNS     string
			Secret  string
			Env     string
			Headers []string
		}
	}
	if err := yaml.Unmarshal(res.YAML, &cfg); err != nil {
		t.Fatal(err)
	}
	pi := cfg.Agents["pi"]
	if want := "pi-catkey pi-claudeish pi-cmdkey pi-experientiallabs pi-keyless pi-withheaders"; strings.Join(pi.Providers, " ") != want {
		t.Errorf("agents.pi.providers = %v, want %s", pi.Providers, want)
	}
	if f := pi.Files["~/.pi/agent/models.json"]; f.From != "~/.config/box/pi-models.json" || f.Check != "pi-models" {
		t.Errorf("agents.pi.files: %+v", pi.Files)
	}
	if s := cfg.Services["pi-claudeish"]; s.Headers[0] != "x-api-key" || s.Env != "BOX_PI_CLAUDEISH_KEY" || s.DNS != "public" {
		t.Errorf("anthropic-совместимый провайдер: %+v", s)
	}
	if s := cfg.Services["pi-keyless"]; s.Secret != "" || s.Host != "open.example.org" {
		t.Errorf("провайдер без ключа не должен требовать секрет: %+v", s)
	}
	if s := cfg.Services["pi-experientiallabs"]; len(s.Headers) != 1 || s.Headers[0] != "Authorization" || s.Secret != "pi-experientiallabs" {
		t.Errorf("openai-совместимый: %+v", s)
	}
	joined := strings.Join(res.Warnings, "\n")
	for _, w := range []string{"local:", "byip:", "override:", "cmdkey:", "claudeish:", "withheaders: headers"} {
		if !strings.Contains(joined, w) {
			t.Errorf("нет предупреждения %q в:\n%s", w, joined)
		}
	}
}

func TestPiImportNothingToImport(t *testing.T) {
	if _, err := buildPiImport([]byte(`{"providers":{"x":{"models":[]}}}`), publicNet); err == nil {
		t.Error("ожидалась ошибка: нет провайдеров с публичным baseUrl")
	}
}

func TestCatFile(t *testing.T) {
	t.Setenv("HOME", "/h")
	for in, want := range map[string]string{
		"!cat ~/.pi/agent/secrets/a.key": "/h/.pi/agent/secrets/a.key",
		"!cat /etc/key":                  "/etc/key",
		"!cat a; rm -rf /":               "",
		"!cat $(whoami)":                 "",
		"!cat a b":                       "",
		"!pass show a":                   "",
	} {
		if got := catFile(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestBuildPiImportSkipsProvidersWithCredentialsInURL(t *testing.T) {
	src := `{"providers":{
	  "ok": {"baseUrl": "https://ok.example.org/v1", "apiKey": "k", "models": [{"id": "m"}]},
	  "userinfo": {"baseUrl": "https://user:URL-SECRET-1111@u.example.org/v1", "apiKey": "k", "models": [{"id": "m"}]},
	  "query": {"baseUrl": "https://q.example.org/v1?api_key=URL-SECRET-2222", "apiKey": "k", "models": [{"id": "m"}]}
	}}`
	res, err := buildPiImport([]byte(src), publicNet)
	if err != nil {
		t.Fatal(err)
	}
	all := string(res.Models) + string(res.YAML) + strings.Join(res.Warnings, "\n")
	for _, secret := range []string{"URL-SECRET-1111", "URL-SECRET-2222"} {
		if strings.Contains(all, secret) {
			t.Errorf("%s попал в models.json, YAML или предупреждения", secret)
		}
	}
	if len(res.Providers) != 1 || res.Providers[0].ID != "ok" {
		t.Errorf("провайдеры: %+v, ожидался только ok", res.Providers)
	}
}

func TestPiImportRejectsProvidersWithOneVariable(t *testing.T) {
	_, err := buildPiImport([]byte(`{"providers":{
		"a-b":{"baseUrl":"https://one.example.com/v1","apiKey":"k1"},
		"a.b":{"baseUrl":"https://two.example.com/v1","apiKey":"k2"}}}`), publicNet)
	if err == nil || !strings.Contains(err.Error(), "BOX_PI_A_B_KEY") {
		t.Fatalf("ожидалась ошибка про общую переменную, получено: %v", err)
	}
}

// A provider that clashes with the rest of the config must leave the disk untouched.
func TestPiImportChecksConfigBeforeWriting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(filepath.Join(home, ".config", "box"), 0o755)
	// The user's box.yaml already has a service with the variable pi import would use.
	os.WriteFile(filepath.Join(home, ".config", "box", "box.yaml"), []byte(
		"services: {mine: {host: mine.example.com, dns: public, secret: mine, env: BOX_PI_ACME_KEY, headers: [Authorization]}}\n"), 0o644)
	models := filepath.Join(home, "models.json")
	os.WriteFile(models, []byte(`{"providers":{"acme":{"baseUrl":"https://llm.example.com/v1","apiKey":"k"}}}`), 0o644)
	fakeProbe(t, map[string]piNet{"llm.example.com": {DNS: "public", CA: []byte("CA")}})
	if err := piImport([]string{"--models", models}); err == nil || !strings.Contains(err.Error(), "BOX_PI_ACME_KEY") {
		t.Fatalf("ожидалась ошибка про занятую переменную, получено: %v", err)
	}
	for _, f := range []string{"pi-models.json", "pi-settings.json", "pi-acme-ca.pem", "box.d/pi-providers.yaml"} {
		if _, err := os.Stat(filepath.Join(home, ".config", "box", f)); !os.IsNotExist(err) {
			t.Errorf("%s записан несмотря на ошибку", f)
		}
	}
	if _, err := config.Load(); err != nil {
		t.Errorf("конфиг сломан: %v", err)
	}
}

// The config load refuses unknown keys: what box pi import writes must pass it.
func TestPiImportFileLoads(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	res, err := buildPiImport([]byte(hostModels), publicNet)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWith(map[string][]byte{"pi-providers.yaml": res.YAML})
	if err != nil {
		t.Fatalf("%v\n%s", err, res.YAML)
	}
	if !slices.Contains(cfg.Agents["pi"].Providers, "pi-experientiallabs") {
		t.Errorf("agents.pi.providers: %v", cfg.Agents["pi"].Providers)
	}
}

// A corporate provider gets the DNS that knows its name and the CA that
// verifies it; a host the probe cannot reach is left out, with the reason.
func TestPiImportCorporateHost(t *testing.T) {
	ca := []byte("-----BEGIN CERTIFICATE-----\nCORP\n-----END CERTIFICATE-----\n")
	nets := map[string]piNet{
		"llm.corp.example.ru": {DNS: "corp", CA: ca},
		"api.example.org":     {DNS: "public"},
	}
	res, err := buildPiImport([]byte(`{"providers":{
		"corp":{"baseUrl":"https://llm.corp.example.ru/v1","apiKey":"k","models":[{"id":"Flash"}]},
		"public":{"baseUrl":"https://api.example.org/v1","apiKey":"k","models":[{"id":"m"}]},
		"gone":{"baseUrl":"https://gone.example.org/v1","apiKey":"k","models":[{"id":"m"}]}}}`),
		func(host string) (piNet, error) {
			if n, ok := nets[host]; ok {
				return n, nil
			}
			return piNet{}, errors.New("имя не находят")
		})
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Services map[string]config.Service
	}
	if err := yaml.Unmarshal(res.YAML, &cfg); err != nil {
		t.Fatal(err)
	}
	if s := cfg.Services["pi-corp"]; s.DNS != "corp" || s.UpstreamCA != "~/.config/box/pi-corp-ca.pem" {
		t.Errorf("корпоративный провайдер: %+v", s)
	}
	if string(res.CAs["pi-corp-ca.pem"]) != string(ca) || len(res.CAs) != 1 {
		t.Errorf("файлы CA: %v", res.CAs)
	}
	if s := cfg.Services["pi-public"]; s.DNS != "public" || s.UpstreamCA != "" {
		t.Errorf("публичный провайдер: %+v", s)
	}
	if _, ok := cfg.Services["pi-gone"]; ok || !strings.Contains(strings.Join(res.Warnings, "\n"), "gone: gone.example.org — имя не находят; пропущен") {
		t.Errorf("недоступный провайдер должен быть пропущен с причиной: %v", res.Warnings)
	}
	if strings.Contains(string(res.Models), "gone") {
		t.Errorf("пропущенный провайдер попал в models.json:\n%s", res.Models)
	}
}

func TestPiSettings(t *testing.T) {
	host := `{"defaultProvider":"corp","defaultModel":"Flash","defaultThinkingLevel":"high","theme":"dark",
		"packages":["npm:x"],"enabledModels":["deepseek/deepseek-v4-pro","corp/Flash","anthropic/claude-x","sonnet"]}`
	data, warns, err := piSettings([]byte(host), []string{"corp"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["defaultProvider"] != "corp" || got["defaultModel"] != "Flash" || got["defaultThinkingLevel"] != "high" {
		t.Errorf("выбор модели: %s", data)
	}
	// The image's own settings stay; the rest of the host's settings does not travel.
	if got["transport"] != "sse" || got["theme"] != nil || got["packages"] != nil {
		t.Errorf("настройки образа и хоста: %s", data)
	}
	if e, _ := json.Marshal(got["enabledModels"]); string(e) != `["corp/Flash","anthropic/claude-x","sonnet"]` {
		t.Errorf("enabledModels = %s", e)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "deepseek/deepseek-v4-pro") {
		t.Errorf("предупреждения: %v", warns)
	}

	// A default whose provider is not in the VM is dropped, pi starts on anthropic.
	data, warns, err = piSettings([]byte(`{"defaultProvider":"experientiallabs","defaultModel":"kimi"}`), []string{"corp"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "experientiallabs") || strings.Contains(string(data), "kimi") {
		t.Errorf("недоступная модель по умолчанию осталась: %s", data)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "Claude по подписке") {
		t.Errorf("предупреждения: %v", warns)
	}
}

// The first import takes the model choice from pi on the host; a choice made
// for box (box setup) survives the next import.
func TestPiImportKeepsBoxChoice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	agent := filepath.Join(home, ".pi", "agent")
	os.MkdirAll(agent, 0o755)
	os.MkdirAll(filepath.Join(home, ".config", "box", "box.d"), 0o755)
	os.WriteFile(filepath.Join(agent, "models.json"), []byte(`{"providers":{
		"labs":{"baseUrl":"https://api.labs.example.org/v1","apiKey":"k","models":[{"id":"kimi"}]},
		"corp":{"baseUrl":"https://llm.corp.example.org/v1","apiKey":"k","models":[{"id":"Flash"},{"id":"Big"}]}}}`), 0o644)
	os.WriteFile(filepath.Join(agent, "settings.json"), []byte(`{"defaultProvider":"labs","defaultModel":"kimi"}`), 0o644)
	ca := []byte("-----BEGIN CERTIFICATE-----\nCORP\n-----END CERTIFICATE-----\n")
	fakeProbe(t, map[string]piNet{
		"api.labs.example.org": {DNS: "public"},
		"llm.corp.example.org": {DNS: "public", CA: ca},
	})
	old := ensureDNS
	ensureDNS = func(*config.Config) error { return nil } // not the resolver of this computer
	t.Cleanup(func() { ensureDNS = old })
	if err := piImport(nil); err != nil {
		t.Fatal(err)
	}
	if p, m := piDefault(); p != "labs" || m != "kimi" {
		t.Fatalf("первый импорт: по умолчанию %s/%s, ожидалось labs/kimi с хоста", p, m)
	}
	if data, err := os.ReadFile(filepath.Join(home, ".config", "box", "pi-corp-ca.pem")); err != nil || string(data) != string(ca) {
		t.Errorf("CA провайдера: %q, %v", data, err)
	}
	if err := setPiDefault("corp", "Flash"); err != nil {
		t.Fatal(err)
	}
	if err := piImport(nil); err != nil {
		t.Fatal(err)
	}
	if got := piDefaultTitle(); got != "corp/Flash" {
		t.Errorf("после повторного импорта по умолчанию %s, ожидалось corp/Flash", got)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if f := cfg.Agents["pi"].Files[config.PiSettingsPath]; f.From != filepath.Join(home, ".config", "box", "pi-settings.json") {
		t.Errorf("agents.pi.files: %+v", cfg.Agents["pi"].Files)
	}
	if s := cfg.Services["pi-corp"]; s.UpstreamCA != filepath.Join(home, ".config", "box", "pi-corp-ca.pem") {
		t.Errorf("upstream_ca: %q", s.UpstreamCA)
	}

	// box pi model: a model of a provider, Claude, or an error with the choice.
	if err := piModel([]string{"labs/kimi"}); err != nil || piDefaultTitle() != "labs/kimi" {
		t.Errorf("box pi model labs/kimi: %v, по умолчанию %s", err, piDefaultTitle())
	}
	if err := piModel([]string{"claude"}); err != nil || piDefaultTitle() != "Claude по подписке" {
		t.Errorf("box pi model claude: %v, по умолчанию %s", err, piDefaultTitle())
	}
	if err := piModel([]string{"corp/Nope"}); err == nil || !strings.Contains(err.Error(), "corp/Big") {
		t.Errorf("неизвестная модель: %v", err)
	}
	if got := piLabels(piOptions(cfg)); strings.Join(got, " ") != "Claude по подписке corp/Flash corp/Big labs/kimi" {
		t.Errorf("модели на выбор: %v", got)
	}
}
