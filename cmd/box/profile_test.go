package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"box/internal/config"
)

var profileTime = time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)

// devProfile is the developer's profile with its own services, as the file
// box setup writes without its header.
func devProfile() ([]byte, error) {
	c, err := builtinCatalog()
	if err != nil {
		return nil, err
	}
	r, err := c.role("dev")
	if err != nil {
		return nil, err
	}
	return c.profile(r, nil)
}

// devConfig installs the developer's profile in a fresh home.
func devConfig(t *testing.T) *config.Config {
	t.Helper()
	c, err := builtinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.role("dev")
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := installProfile(c, r, nil, profileTime)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestProfileInstall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := devConfig(t)
	if g := cfg.ServicesOfKind("gitlab"); len(g) != 1 || cfg.Services[g[0]].Verify == "" {
		t.Errorf("GitLab из профиля: %v %+v", g, cfg.DNS)
	}
	p, ok := installedProfileInfo()
	if !ok || p.role != "dev" || p.installed != "2026-11-18T10:00:00Z" || strings.Join(p.services, ",") != "gitlab,github" {
		t.Errorf("профиль: %+v", p)
	}
	var out bytes.Buffer
	if err := profileShow(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Разработчик (dev)", "gitlab → gitlab.com", "github → github.com", "analyst"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("box profile: нет %q:\n%s", want, out.String())
		}
	}
	// The written file is the profile itself under a header: the whole config loads from disk.
	if cfg, err := config.Load(); err != nil || cfg.Services["github"].Host != "github.com" {
		t.Errorf("конфиг с поставленным профилем: %v", err)
	}
}

func TestProfileShowWithoutProfile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var out bytes.Buffer
	if err := profileShow(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "не выбран") || !strings.Contains(out.String(), "box setup") {
		t.Errorf("без профиля:\n%s", out.String())
	}
}

// box.yaml is laid over the profile: a field changed there wins.
func TestProfileUnderBoxYAML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(config.Dir(), 0o755)
	os.WriteFile(config.Dir()+"/box.yaml", []byte("services:\n  github:\n    host: github.example.org\n    dns: public\n"), 0o644)
	cfg := devConfig(t)
	if cfg.Services["github"].Host != "github.example.org" || cfg.Services["github"].Env != "GITHUB_TOKEN" {
		t.Errorf("box.yaml поверх профиля: %+v", cfg.Services["github"])
	}
}

// A profile that breaks the config is not written.
func TestProfileInstallRefusesBroken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c, err := builtinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	bad := role{name: "bad", title: "x", agents: []string{"claude"}, config: map[string]any{"services": map[string]any{"x": map[string]any{"host": "Not A Host"}}}}
	if _, _, err := installProfile(c, &bad, nil, profileTime); err == nil {
		t.Fatal("сломанный профиль поставлен")
	}
	if _, err := os.Stat(config.ProfilePath()); err == nil {
		t.Error("файл сломанного профиля записан")
	}
}

// A profile file written before roles has no role: box setup asks again.
func TestProfileFileOfOldFormat(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(config.Dir()+"/box.d", 0o755)
	os.WriteFile(config.ProfilePath(), []byte("# source: /x/catalog/corp\n\ndns: {corp: [10.0.0.1]}\n"), 0o644)
	if _, ok := installedProfileInfo(); ok {
		t.Error("файл без роли принят за профиль")
	}
}
