package main

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"box/internal/config"
)

// Every role shipped in the repository loads over the built-in config with its
// own services, with every service of the catalog and with none.
func TestBuiltinProfilesLoad(t *testing.T) {
	c, err := builtinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if c.roles[0].name != "dev" {
		t.Errorf("первым — разработчик: %s", c.roles[0].name)
	}
	builtin, err := config.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range c.roles {
		for _, a := range r.agents {
			if _, ok := builtin.Agents[a]; !ok {
				t.Errorf("%s: нет агента %q", r.name, a)
			}
		}
		for _, chosen := range [][]string{nil, c.names(), {}} {
			t.Setenv("HOME", t.TempDir())
			data, err := c.profile(&r, chosen)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := config.LoadWith(map[string][]byte{config.ProfileFile: data}); err != nil {
				t.Errorf("%s %v: %v", r.name, chosen, err)
			}
		}
	}
	// The developer: GitLab where the agent works and pushes, never with untrusted code.
	dev, _ := c.role("dev")
	t.Setenv("HOME", t.TempDir())
	cfg, _, err := installProfile(c, dev, nil, profileTime)
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.ServicesOfKind("gitlab")
	if len(g) != 1 {
		t.Fatalf("kind: gitlab — %v", g)
	}
	for mode, want := range map[string]bool{"untrusted": false, "box": true, "task": true, "machine": true} {
		names, _ := cfg.AgentServices(mode, "claude")
		if mode == "machine" {
			names, _ = cfg.MachineServices()
		}
		if slices.Contains(names, g[0]) != want {
			t.Errorf("режим %s: GitLab в %v, ожидали %v", mode, names, want)
		}
	}
	// Packages come with the role, and only where the person works beside the agent.
	for mode, want := range map[string]bool{"untrusted": false, "box": true, "task": false} {
		names, _ := cfg.AgentServices(mode, "claude")
		if slices.Contains(names, "pypi") != want {
			t.Errorf("режим %s: pypi в %v, ожидали %v", mode, names, want)
		}
	}
}

// A service not chosen is not in the config at all: no token goes to its host.
func TestProfileInstallsChosenServices(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c, err := builtinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	dev, _ := c.role("dev")
	cfg, p, err := installProfile(c, dev, []string{"github"}, profileTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Services["gitlab"]; ok || cfg.Services["github"].Host != "github.com" {
		t.Errorf("выбран только github: %v", slices.Sorted(maps.Keys(cfg.Services)))
	}
	if p.role != "dev" || strings.Join(p.services, ",") != "github" {
		t.Errorf("профиль: %+v", p)
	}
	// None chosen: the common part and the role's config alone.
	cfg, p, err = installProfile(c, dev, []string{}, profileTime)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.services) != 0 {
		t.Errorf("без сервисов: %+v", p)
	}
	for _, name := range []string{"gitlab", "github"} {
		if _, ok := cfg.Services[name]; ok {
			t.Errorf("сервис %s в профиле без выбора", name)
		}
	}
	if _, _, err := installProfile(c, dev, []string{"wiki"}, profileTime); err == nil || !strings.Contains(err.Error(), "нет сервиса") {
		t.Errorf("неизвестный сервис: %v", err)
	}
	if _, err := c.role("manager"); err == nil || !strings.Contains(err.Error(), "dev") {
		t.Errorf("неизвестная роль: %v", err)
	}
}

func TestCatalogRules(t *testing.T) {
	fsys := func(files map[string]string) fstest.MapFS {
		m := fstest.MapFS{}
		for name, body := range files {
			m[name] = &fstest.MapFile{Data: []byte(body)}
		}
		return m
	}
	wiki := "host: wiki.example.org\ndns: public\ndescription: \"Wiki: страницы\"\n"
	role := "title: Писатель\nagents: [claude]\nservices: [wiki]\n"
	c, err := readCatalog(fsys(map[string]string{"services/wiki.yaml": wiki, "roles/writer.yaml": role}))
	if err != nil || strings.Join(c.names(), ",") != "wiki" || c.roles[0].name != "writer" {
		t.Fatalf("каталог без company.yaml: %+v %v", c, err)
	}
	if _, err := c.profile(&c.roles[0], nil); err != nil {
		t.Error(err)
	}
	cases := map[string]map[string]string{
		"имя файла не имя":      {"services/Wiki.yaml": wiki, "roles/writer.yaml": role},
		"список вместо полей":   {"services/wiki.yaml": "- host\n", "roles/writer.yaml": role},
		"чужое поле сервиса":    {"services/wiki.yaml": wiki + "hots: x\n", "roles/writer.yaml": role},
		"нет ролей":             {"services/wiki.yaml": wiki},
		"роль без агентов":      {"services/wiki.yaml": wiki, "roles/writer.yaml": "title: Писатель\n"},
		"роль с чужим сервисом": {"services/wiki.yaml": wiki, "roles/writer.yaml": "title: П\nagents: [claude]\nservices: [jira]\n"},
		"чужое поле в роли":     {"services/wiki.yaml": wiki, "roles/writer.yaml": role + "titel: x\n"},
		"чужое поле в company":  {"services/wiki.yaml": wiki, "roles/writer.yaml": role, "company.yaml": "corp_ca: x\n"},
	}
	for what, files := range cases {
		t.Run(what, func(t *testing.T) {
			if _, err := readCatalog(fsys(files)); err == nil {
				t.Error("каталог принят")
			}
		})
	}
}

func TestVerifyToken(t *testing.T) {
	var got string
	client := fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/ok":
			w.Write([]byte(`{"name": "ivanov", "displayName": "Иванов"}`))
		case "/sso":
			http.Redirect(w, r, "https://sso.example.org/login", http.StatusFound)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	svc := config.Service{Host: "jira.test", Secret: "jira", Env: "JIRA_TOKEN", Headers: []string{"Authorization"}}

	svc.Verify = "/ok"
	if user, err := verifyToken(client, svc, "tok"); err != nil || user != "ivanov" || got != "Bearer tok" {
		t.Errorf("верный токен: %q %v, заголовок %q", user, err, got)
	}
	svc.Verify = "/denied"
	if _, err := verifyToken(client, svc, "tok"); !errors.Is(err, errTokenRefused) {
		t.Errorf("401 — неверный токен: %v", err)
	}
	// A redirect is not followed, and it says nothing about the token.
	svc.Verify = "/sso"
	if _, err := verifyToken(client, svc, "tok"); err == nil || errors.Is(err, errTokenRefused) {
		t.Errorf("редирект: %v", err)
	}
	svc.Verify, svc.User = "/ok", "robot"
	if _, err := verifyToken(client, svc, "tok"); err != nil || got != "Basic cm9ib3Q6dG9r" {
		t.Errorf("Basic: %v %q", err, got)
	}
}

func TestLoginsOfShareSecret(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := devConfig(t)
	var titles []string
	for _, l := range loginsOf(cfg, []string{"claude", "codex", "pi"}, []string{"gitlab", "github"}) {
		titles = append(titles, l.secret+"="+l.title)
	}
	want := "claude=Claude Code, pi|codex=Codex|gitlab=GitLab|github=GitHub"
	if strings.Join(titles, "|") != want {
		t.Errorf("входы:\n%s\nожидали:\n%s", strings.Join(titles, "|"), want)
	}
}

// pi alone shares the Claude subscription: its login is claude setup-token too.
func TestPiLoginIsClaudeSubscription(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	l := loginsOf(cfg, []string{"pi"}, nil)
	if len(l) != 1 || l[0].secret != "claude" || strings.Join(l[0].svc.LoginCommand, " ") != "claude setup-token" ||
		l[0].svc.TokenPattern == "" || !strings.Contains(l[0].about, "Claude по подписке") {
		t.Errorf("вход pi: %+v", l)
	}
}

func TestTitleOf(t *testing.T) {
	for desc, want := range map[string]string{
		"GitLab: репозитории, merge requests":  "GitLab",
		"Claude Code, подписка Claude Pro/Max": "Claude Code",
		"":     "x",
		"Wiki": "Wiki",
	} {
		if got := titleOf(desc, "x"); got != want {
			t.Errorf("titleOf(%q) = %q, ожидали %q", desc, got, want)
		}
	}
}

// box add|rm change the installed profile like box setup does, and list a
// tool of the built-in config next to the services of the catalog.
func TestCatalogAddRm(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c, err := builtinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	dev, _ := c.role("dev")
	if _, _, err := installProfile(c, dev, []string{"gitlab", "github"}, profileTime); err != nil {
		t.Fatal(err)
	}
	services := func() string { p, _ := installedProfileInfo(); return strings.Join(p.services, ",") }
	if err := rmCommand([]string{"gitlab"}); err != nil || services() != "github" {
		t.Fatalf("rm gitlab: %v, сервисы %q", err, services())
	}
	if err := addCommand([]string{"gitlab"}); err != nil || services() != "github,gitlab" {
		t.Fatalf("add gitlab: %v, сервисы %q", err, services())
	}
	if err := addCommand([]string{"gitlab"}); err != nil || services() != "github,gitlab" {
		t.Fatalf("повторный add: %v, сервисы %q", err, services())
	}
	if err := addCommand([]string{"нет-такого"}); err == nil || !strings.Contains(err.Error(), "box catalog") {
		t.Errorf("неизвестное имя: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	items := catalogItems(c, cfg, installedProfile{services: []string{"github"}}, true)
	on := map[string]bool{}
	for _, it := range items {
		on[it.name] = it.on
	}
	if !on["github"] || on["gitlab"] {
		t.Errorf("сервисы в каталоге: %v", on)
	}
	if _, ok := on["gitleaks"]; !ok {
		t.Errorf("инструмента gitleaks нет в каталоге: %v", on)
	}
}
