package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"box/internal/config"
	"box/internal/sandbox"
)

// writeProfile puts a project profile into the test home's ~/.config/box/projects.
func writeProfile(t *testing.T, name, data string) {
	t.Helper()
	dir := projectsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// parseSession parses session flags as box does and applies flags and profile.
func parseSession(t *testing.T, cfg *config.Config, mode, workdir string, args ...string) (sandbox.Session, *profile, error) {
	t.Helper()
	fs := flag.NewFlagSet(mode, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agent := fs.String("agent", cfg.DefaultAgent, "")
	docker := fs.Bool("docker", false, "")
	var flags sessionFlags
	flags.register(fs)
	if err := fs.Parse(args); err != nil {
		return sandbox.Session{}, nil, err
	}
	s := sandbox.Session{Mode: mode, Agent: *agent, Docker: *docker, Workdir: workdir}
	p, err := flags.apply(cfg, &s, flagsSet(fs))
	return s, p, err
}

func TestSessionFlagsValidated(t *testing.T) {
	for _, args := range [][]string{
		{"--cpus", "0"}, {"--cpus", "-2"}, {"--cpus", "many"},
		{"--memory", "lots"}, {"--memory", "8"}, {"--memory", "8GB"},
		{"--mount", "/src:/etc"}, {"--mount", "/src:/home/agent/.codex"}, {"--mount", "/src:x:y:rw"},
	} {
		cfg := testConfig(t)
		if _, _, err := parseSession(t, cfg, "box", t.TempDir(), args...); err == nil {
			t.Errorf("%v: ожидалась ошибка", args)
		}
	}
	cfg := testConfig(t)
	work, proto := t.TempDir(), t.TempDir()
	s, _, err := parseSession(t, cfg, "box", work, "--cpus", "8", "--memory", "12G", "--mount", proto, "--mount", proto+":/home/agent/p:rw")
	if err != nil {
		t.Fatal(err)
	}
	if s.CPUs != 8 || s.Memory != "12G" {
		t.Errorf("ресурсы: %+v", s)
	}
	if cfg.Resources.CPUs == 8 || cfg.Resources.Memory == "12G" {
		t.Errorf("apply не должен менять cfg.Resources: %+v", cfg.Resources)
	}
	want := []sandbox.Mount{{Host: proto, Guest: "/mnt/" + filepath.Base(proto)}, {Host: proto, Guest: "/home/agent/p", RW: true}}
	if !slices.Equal(s.Mounts, want) {
		t.Errorf("папки: %+v", s.Mounts)
	}
	// Writable extra folders get the report after the session, read-only ones do not.
	if got := rwMounts(s); !reportsWorkdir(cfg, s) || !slices.Equal(got, []string{proto}) {
		t.Errorf("отчёт после сессии для %v", got)
	}
}

func TestTaskTakesNothingFromHost(t *testing.T) {
	cfg := testConfig(t)
	if _, _, err := parseSession(t, cfg, "task", "", "--mount", t.TempDir()); err == nil || !strings.Contains(err.Error(), "task") {
		t.Errorf("task с --mount: %v", err)
	}
	if err := run([]string{"task", "--mount", t.TempDir(), "--repo", "g/p", "fix"}); err == nil || !strings.Contains(err.Error(), "--mount") {
		t.Errorf("box task --mount: %v", err)
	}
	// A profile does not apply to task: the project is cloned in the VM.
	home, _ := os.UserHomeDir()
	writeProfile(t, "all.yaml", "path: ~/\nagent: codex\nmounts: [~/proto]\n")
	s, p, err := parseSession(t, cfg, "task", "")
	if err != nil || p != nil || s.Agent != cfg.DefaultAgent || len(s.Mounts) != 0 {
		t.Errorf("task с профилем %s: %+v %v %v", home, s, p, err)
	}
}

func TestProfileByLongestPrefix(t *testing.T) {
	cfg := testConfig(t)
	home, _ := os.UserHomeDir()
	for _, d := range []string{"Projects/shop/api", "Projects/shopping", "Projects/other", "elsewhere"} {
		os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	writeProfile(t, "projects.yaml", "path: ~/Projects\n")
	writeProfile(t, "shop.yaml", "path: ~/Projects/shop\n")
	profiles, err := loadProfiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]string{
		"Projects/shop":     "shop.yaml",
		"Projects/shop/api": "shop.yaml",
		"Projects/shopping": "projects.yaml", // a prefix of the name is not a parent folder
		"Projects/other":    "projects.yaml",
		"elsewhere":         "",
	} {
		got := ""
		if p := profileFor(profiles, filepath.Join(home, dir)); p != nil {
			got = filepath.Base(p.file)
		}
		if got != want {
			t.Errorf("%s: профиль %q, ждали %q", dir, got, want)
		}
	}
}

func TestFlagsWinOverProfile(t *testing.T) {
	cfg := testConfig(t)
	home, _ := os.UserHomeDir()
	work := filepath.Join(home, "Projects", "shop")
	proto := filepath.Join(home, "Projects", "proto")
	os.MkdirAll(work, 0o755)
	os.MkdirAll(proto, 0o755)
	writeProfile(t, "shop.yaml", `path: ~/Projects/shop
agent: codex
docker: true
services: [github]
resources: {cpus: 8, memory: 12G}
mounts: [~/Projects/proto:ro]
`)
	s, p, err := parseSession(t, cfg, "untrusted", work)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || s.Agent != "codex" || !s.Docker || !slices.Equal(s.Services, []string{"github"}) ||
		s.CPUs != 8 || s.Memory != "12G" ||
		!slices.Equal(s.Mounts, []sandbox.Mount{{Host: proto, Guest: "/mnt/proto"}}) {
		t.Errorf("профиль не применён: %+v %+v", s, cfg.Resources)
	}

	s, _, err = parseSession(t, cfg, "box", work, "--agent", "pi", "--docker=false", "--cpus", "2", "--mount", proto+":rw")
	if err != nil {
		t.Fatal(err)
	}
	if s.Agent != "pi" || s.Docker || s.CPUs != 2 || s.Memory != "12G" {
		t.Errorf("флаги должны быть важнее профиля: %+v %+v", s, cfg.Resources)
	}
	if !slices.Equal(s.Mounts, []sandbox.Mount{{Host: proto, Guest: "/mnt/proto", RW: true}}) {
		t.Errorf("--mount должен заменить папку профиля: %+v", s.Mounts)
	}
}

// box ask stays read-only: a writable folder of the profile is mounted read-only
// there instead of failing the session.
func TestProfileMountReadOnlyInAsk(t *testing.T) {
	cfg := testConfig(t)
	home, _ := os.UserHomeDir()
	work := filepath.Join(home, "shop")
	os.MkdirAll(work, 0o755)
	writeProfile(t, "shop.yaml", "path: ~/shop\nmounts: [\"~/proto:rw\"]\n")
	s, _, err := parseSession(t, cfg, "untrusted", work)
	if err != nil || len(s.Mounts) != 1 || s.Mounts[0].RW {
		t.Errorf("ask: %+v %v", s.Mounts, err)
	}
	s, _, err = parseSession(t, cfg, "box", work)
	if err != nil || len(s.Mounts) != 1 || !s.Mounts[0].RW {
		t.Errorf("box: %+v %v", s.Mounts, err)
	}
}

func TestProfileRejected(t *testing.T) {
	for what, data := range map[string]string{
		"сервиса нет в конфиге": "path: ~/p\nservices: [sonar]\n",
		"чужой LLM":           "path: ~/p\nservices: [chatgpt]\n",
		"нет агента":          "path: ~/p\nagent: nope\n",
		"режим":               "path: ~/p\nmode: box\n",
		"on_violation":        "path: ~/p\non_violation: block\n",
		"mount режима":        "path: ~/p\nmount: rw\n",
		"неизвестное поле":    "path: ~/p\ndokcer: true\n",
		"docker_disk":         "path: ~/p\nresources: {docker_disk: 100G}\n",
		"плохие cpus":         "path: ~/p\nresources: {cpus: -1}\n",
		"плохая память":       "path: ~/p\nresources: {memory: lots}\n",
		"плохая папка":        "path: ~/p\nmounts: [\"~/x:/etc\"]\n",
		"относительная папка": "path: ~/p\nmounts: [shared]\n",
		"без path":            "agent: codex\n",
		"относительный path":  "path: Projects/p\n",
		"пустой файл":         "",
	} {
		cfg := testConfig(t)
		writeProfile(t, "p.yaml", data)
		if _, err := loadProfiles(cfg); err == nil {
			t.Errorf("%s: ожидалась ошибка", what)
		}
	}
	cfg := testConfig(t)
	writeProfile(t, "a.yaml", "path: ~/p\n")
	writeProfile(t, "b.yaml", "path: ~/p/\n")
	if _, err := loadProfiles(cfg); err == nil {
		t.Error("два профиля одной папки")
	}
}

// A service from the config may be added; the line printed at start names it.
func TestProfileAddsConfiguredService(t *testing.T) {
	cfg := testConfig(t)
	cfg.Services["sonar"] = config.Service{Host: "sonar.example.corp", DNS: "corp"}
	home, _ := os.UserHomeDir()
	work := filepath.Join(home, "shop")
	os.MkdirAll(work, 0o755)
	writeProfile(t, "shop.yaml", "path: ~/shop\nservices: [sonar, gitlab]\ndocker: true\nresources: {cpus: 8}\n")
	profiles, err := loadProfiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := sandbox.Session{Mode: "box", Agent: "claude", Workdir: work}
	changed := applyProfile(cfg, &s, profileFor(profiles, work), map[string]bool{})
	// gitlab is in box mode already: not shown as added.
	if want := []string{"+sonar", "docker", "8 CPU"}; !slices.Equal(changed, want) {
		t.Errorf("строка профиля: %v, ждали %v", changed, want)
	}
	names, err := sandbox.SessionServices(cfg, s)
	if err != nil || !slices.Contains(names, "sonar") {
		t.Errorf("сервисы сессии: %v %v", names, err)
	}
}

// box project init writes a profile that a session accepts, and does not
// overwrite one or leave behind a file that would stop every session.
func TestProjectInit(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	if err := run([]string{"project", "init", dir, "--agent", "claude", "--docker", "--cpus", "4", "--memory", "8G", "--name", "shop"}); err != nil {
		t.Fatal(err)
	}
	profiles, err := loadProfiles(cfg)
	if err != nil || len(profiles) != 1 {
		t.Fatalf("профили: %v, %v", profiles, err)
	}
	if p := profiles[0]; p.Agent != "claude" || !p.Docker || p.Resources.CPUs != 4 || p.Resources.Memory != "8G" {
		t.Errorf("записано не то: %+v", p)
	}
	if err := run([]string{"project", "init", dir, "--name", "shop"}); err == nil || !strings.Contains(err.Error(), "уже есть") {
		t.Errorf("перезапись профиля: %v", err)
	}
	// The same folder under another name would be refused by every session.
	if err := run([]string{"project", "init", dir, "--name", "shop2"}); err == nil {
		t.Error("та же папка под другим именем принята")
	}
	if _, err := os.Stat(filepath.Join(projectsDir(), "shop2.yaml")); !os.IsNotExist(err) {
		t.Errorf("отвергнутый файл остался: %v", err)
	}
	if err := run([]string{"project", "init", t.TempDir(), "--service", "нет-такого"}); err == nil {
		t.Error("неизвестный сервис принят")
	}
}

// --dry-run says which layer each setting comes from.
func TestDryRunShowsLayers(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	writeProfile(t, "p.yaml", "path: "+dir+"\ndocker: true\nresources: {cpus: 4}\n")
	profiles, err := loadProfiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := sandbox.Session{Mode: "box", Agent: cfg.DefaultAgent, Workdir: dir, Docker: true, CPUs: 4, Memory: "6G"}
	var out strings.Builder
	if err := dryRun(&out, cfg, s, profiles[0]); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"default_agent", "docker:    да  [projects/p.yaml]", "процессоры: 4  [projects/p.yaml]", "[флаг --memory]", "box.d/00-profile.yaml"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("нет %q:\n%s", want, out.String())
		}
	}
}
