package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"box/internal/config"
	"box/internal/dns"
)

type boxdEntry struct {
	Host  string   `yaml:"host,omitempty"`
	Env   string   `yaml:"env,omitempty"`
	Modes []string `yaml:"modes,omitempty"`
}

type boxdFile struct {
	Default string               `yaml:"default_agent,omitempty"`
	Entries map[string]boxdEntry `yaml:"services"`
}

// Every case changes one thing; the expected file differs from the input only there.
func TestYAMLDocEditsInPlace(t *testing.T) {
	const handEdited = `# header
default_agent: pi  # my choice

services:
  # sonar: the corp one
  sonar:
    host: sonar.corp
    # the token is in the Keychain
    env: SONAR_TOKEN
    descripton: typo stays

  nexus:
    host: nexus.corp
    modes:
    - box
# footer
`
	cases := []struct {
		name, in, want string
		change         func(*boxdFile)
	}{
		{"новая запись в пустой файл", "", "# h\nservices:\n  sonar:\n    host: a\n",
			func(f *boxdFile) { f.Entries["sonar"] = boxdEntry{Host: "a"} }},
		{"новая запись в конец секции", handEdited,
			strings.Replace(handEdited, "    - box\n", "    - box\n  zeta:\n    host: z\n", 1),
			func(f *boxdFile) { f.Entries["zeta"] = boxdEntry{Host: "z"} }},
		{"поле записи: остальное и опечатка на месте", handEdited,
			strings.Replace(handEdited, "host: sonar.corp", "host: sonar.example.org", 1),
			func(f *boxdFile) { e := f.Entries["sonar"]; e.Host = "sonar.example.org"; f.Entries["sonar"] = e }},
		{"поле убрано со своим комментарием, новое — в конце записи", handEdited,
			strings.Replace(handEdited, "    # the token is in the Keychain\n    env: SONAR_TOKEN\n    descripton: typo stays\n",
				"    descripton: typo stays\n    modes:\n      - untrusted\n", 1),
			func(f *boxdFile) { f.Entries["sonar"] = boxdEntry{Host: "sonar.corp", Modes: []string{"untrusted"}} }},
		{"список без отступа заменён", handEdited,
			strings.Replace(handEdited, "    modes:\n    - box\n", "    modes:\n      - task\n", 1),
			func(f *boxdFile) { f.Entries["nexus"] = boxdEntry{Host: "nexus.corp", Modes: []string{"task"}} }},
		{"запись убрана со своим комментарием", handEdited,
			strings.Replace(handEdited, "  # sonar: the corp one\n  sonar:\n    host: sonar.corp\n    # the token is in the Keychain\n    env: SONAR_TOKEN\n    descripton: typo stays\n\n", "", 1),
			func(f *boxdFile) { delete(f.Entries, "sonar") }},
		{"последняя запись убрана", handEdited,
			strings.Replace(handEdited, "  nexus:\n    host: nexus.corp\n    modes:\n    - box\n", "", 1),
			func(f *boxdFile) { delete(f.Entries, "nexus") }},
		{"значение верхнего уровня: комментарий в строке остался", handEdited,
			strings.Replace(handEdited, "default_agent: pi  # my choice", "default_agent: claude # my choice", 1),
			func(f *boxdFile) { f.Default = "claude" }},
		{"значение верхнего уровня убрано, шапка осталась", handEdited,
			strings.Replace(handEdited, "default_agent: pi  # my choice\n", "", 1),
			func(f *boxdFile) { f.Default = "" }},
		{"нового ключа верхнего уровня нет — дописан", "services:\n  a:\n    host: a\n",
			"services:\n  a:\n    host: a\ndefault_agent: x\n",
			func(f *boxdFile) { f.Default = "x" }},
		{"старый формат с отступом 4", "services:\n    a:\n        host: a\n        modes:\n            - box\n",
			"services:\n    a:\n        host: a\n        modes:\n            - box\n    b:\n        host: b\n",
			func(f *boxdFile) { f.Entries["b"] = boxdEntry{Host: "b"} }},
		{"комментарий с края внутри записи", "services:\n  a:\n    host: a\n# env: OLD\n    env: A\n  b:\n    host: b\n",
			"services:\n  b:\n    host: b\n",
			func(f *boxdFile) { delete(f.Entries, "a") }},
		{"пустая секция", "# h\nservices:\n", "# h\nservices:\n  a:\n    host: a\n",
			func(f *boxdFile) { f.Entries["a"] = boxdEntry{Host: "a"} }},
		{"секция в одну строку", "x: 1 # keep\nservices: {a: {host: a}}\n", "x: 1 # keep\nservices: {a: {host: a}, b: {host: b}}\n",
			func(f *boxdFile) { f.Entries["b"] = boxdEntry{Host: "b"} }},
		{"запись в одну строку: опечатка осталась", "services:\n  a: {host: a, descripton: x} # mine\n", "services:\n  a: {host: b, descripton: x} # mine\n",
			func(f *boxdFile) { f.Entries["a"] = boxdEntry{Host: "b"} }},
		{"без изменений — те же байты", "services:\n  a: {host: a, descripton: x}\n", "services:\n  a: {host: a, descripton: x}\n",
			func(f *boxdFile) { f.Entries["a"] = boxdEntry{Host: "a"} }},
		{"нет такой записи — ничего", handEdited, handEdited,
			func(f *boxdFile) { delete(f.Entries, "nope") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The document alone, without the config check: boxdFile is not box's config.
			var before, after boxdFile
			_ = yamlUnmarshalBoth([]byte(c.in), &before, &after)
			c.change(&after)
			doc := newYAMLDoc([]byte(c.in), "# h\n")
			if err := doc.apply(before, after); err != nil {
				t.Fatal(err)
			}
			if got := string(doc.bytes([]byte(c.in))); got != c.want {
				t.Errorf("получено:\n%s\nожидалось:\n%s", got, c.want)
			}
		})
	}
}

// What box writes back must be what it meant to write: the test reads it back.
func TestYAMLDocResultDecodes(t *testing.T) {
	in := "services:\n  a:\n    host: a\n    modes:\n    - box\n"
	var before, after boxdFile
	_ = yamlUnmarshalBoth([]byte(in), &before, &after)
	after.Entries["a"] = boxdEntry{Host: "a", Env: "A_TOKEN", Modes: []string{"box"}}
	after.Entries["b"] = boxdEntry{Host: "b"}
	doc := newYAMLDoc([]byte(in), "")
	if err := doc.apply(before, after); err != nil {
		t.Fatal(err)
	}
	var back, unused boxdFile
	if err := yamlUnmarshalBoth(doc.bytes(nil), &back, &unused); err != nil {
		t.Fatal(err)
	}
	if back.Entries["a"].Env != "A_TOKEN" || !slices.Equal(back.Entries["a"].Modes, []string{"box"}) || back.Entries["b"].Host != "b" {
		t.Errorf("%+v\n%s", back, doc.bytes(nil))
	}
}

func yamlUnmarshalBoth(data []byte, a, b *boxdFile) error {
	for _, p := range []*boxdFile{a, b} {
		if err := yaml.Unmarshal(data, p); err != nil {
			return err
		}
		makeMaps(p)
	}
	return nil
}

// A hand-edited agents.yaml: an agent with providers and files, which box
// agents add does not write, and comments. add, default and rm change only
// their own lines.
func TestAgentsCommandsKeepHandEdits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	addOpenAI(t)
	const hand = `# Агенты из box agents add и агент по умолчанию. Можно править руками: формат тот же, что в box.yaml.
default_agent: claude   # мой выбор

agents:
  # свой агент, руками
  mine:
    description: "Мой агент"
    image: box-mine:latest
    build: ~/.config/box/agents/mine
    command: [mine, --yolo]
    llm: openai
    providers:
      - openai
    files:
      ~/.mine/config.json:
        from: ~/.config/box/mine.json
`
	file := agentsFile()
	write(t, file, hand)
	if err := agentsAdd([]string{"opencode", "--npm", "opencode-ai", "--llm", "openai"}); err != nil {
		t.Fatal(err)
	}
	added := read(t, file)
	if !strings.HasPrefix(added, hand) || !strings.Contains(added[len(hand):], "  opencode:\n    image: box-opencode:latest\n") {
		t.Errorf("add:\n%s", added)
	}
	if err := agentsDefault("opencode"); err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, file), strings.Replace(added, "default_agent: claude   # мой выбор", "default_agent: opencode # мой выбор", 1); got != want {
		t.Errorf("default:\n%s\nожидалось:\n%s", got, want)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Agents["mine"]; !slices.Equal(a.Providers, []string{"openai"}) || len(a.Files) != 1 || cfg.DefaultAgent != "opencode" {
		t.Errorf("mine: %+v, default %s", a, cfg.DefaultAgent)
	}
	if err := agentsRemove("opencode"); err != nil {
		t.Fatal(err)
	}
	// The default was the removed agent: its line goes, the header stays.
	if got, want := read(t, file), strings.Replace(hand, "default_agent: claude   # мой выбор\n", "", 1); got != want {
		t.Errorf("rm:\n%s\nожидалось:\n%s", got, want)
	}
}

// A key box does not know (a typo) is never dropped: either the command
// works around it, or the strict config load refuses and the file stays.
func TestAgentsDefaultKeepsUnknownKeys(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	addOpenAI(t)
	const hand = "agents:\n  mine:\n    image: box-mine:latest\n    command: [mine]\n    llm: openai\n    provders: [openai]\n"
	file := agentsFile()
	write(t, file, hand)
	_ = agentsDefault("codex")
	if got := read(t, file); !strings.HasPrefix(got, hand) {
		t.Errorf("запись с неизвестным ключом изменена:\n%s", got)
	}
}

// box service add, set and rm touch only their entry; set changes only the
// given fields and keeps the rest of the entry, comments included.
func TestServiceCommandsKeepHandEdits(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ensureDNS = func(*config.Config) error { return nil }
	t.Cleanup(func() { ensureDNS = dns.EnsureCurrent })
	const hand = `# Сервисы, заведённые через box service add. Можно править руками: формат тот же, что services: в box.yaml.
services:
  # SonarQube команды
  sonar:
    host: sonar.example.org
    dns: public   # снаружи
    secret: sonar
    env: SONAR_TOKEN
    headers: [Authorization]
    description: SonarQube
    modes: [box]

  docs:
    host: docs.example.org
    dns: public
    description: Документация
    modes: [box, task]
`
	file := servicesFile()
	write(t, file, hand)
	if err := serviceAdd([]string{"nexus", "--host", "nexus.example.org", "--description", "Nexus", "--no-token"}, false); err != nil {
		t.Fatal(err)
	}
	added := read(t, file)
	if !strings.HasPrefix(added, hand) || !strings.Contains(added[len(hand):], "  nexus:\n    host: nexus.example.org\n") {
		t.Errorf("add:\n%s", added)
	}
	if err := serviceAdd([]string{"sonar", "--description", "SonarQube, проверка кода"}, true); err != nil {
		t.Fatal(err)
	}
	set := read(t, file)
	if want := strings.Replace(added, "description: SonarQube\n", "description: SonarQube, проверка кода\n", 1); set != want {
		t.Errorf("set:\n%s\nожидалось:\n%s", set, want)
	}
	if err := serviceRemove("nexus"); err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, file), strings.Replace(hand, "description: SonarQube\n", "description: SonarQube, проверка кода\n", 1); got != want {
		t.Errorf("rm:\n%s\nожидалось:\n%s", got, want)
	}
	if err := serviceRemove("sonar"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, file); strings.Contains(got, "sonar") || !strings.Contains(got, "services:\n  docs:\n") {
		t.Errorf("rm первой записи:\n%s", got)
	}
}

// box tools add writes its entry, and a failed download takes it out again:
// the file is back to the same bytes. box tools rm keeps the neighbours.
func TestToolsCommandsKeepHandEdits(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sum := strings.Repeat("a", 64)
	hand := `# Инструменты из box tools add. Можно править руками: формат тот же, что tools: в box.yaml.
tools:
  # yq из релиза
  yq:
    url: https://example.org/yq
    sha256: ` + sum + `
    description: yq
`
	file := toolsFile()
	write(t, file, hand)
	// Nothing listens on port 1: the download fails at once.
	err := toolsAdd([]string{"jq", "--url", "https://127.0.0.1:1/jq", "--sha256", sum, "--description", "jq"})
	if err == nil {
		t.Fatal("скачивание с закрытого порта прошло")
	}
	if got := read(t, file); got != hand {
		t.Errorf("после неудачного add:\n%s", got)
	}
	if _, err := updateTools(func(u *userTools) error {
		u.Tools["jq"] = config.Tool{URL: "https://example.org/jq", SHA256: sum, Description: "jq"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, file); !strings.HasPrefix(got, hand) || !strings.Contains(got[len(hand):], "  jq:\n    url: https://example.org/jq\n") {
		t.Errorf("add:\n%s", got)
	}
	if err := toolsRemove("jq"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, file); got != hand {
		t.Errorf("rm:\n%s", got)
	}
}

func addOpenAI(t *testing.T) {
	t.Helper()
	if _, err := updateServices(servicesFile(), func(u userServices) error {
		u.Services["openai"] = config.Service{Host: "api.openai.com", DNS: "public", Secret: "openai", Env: "OPENAI_API_KEY", Headers: []string{"Authorization"}, Description: "OpenAI"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, file, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
