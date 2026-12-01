package main

import (
	"bufio"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"box/internal/config"
	"box/internal/policy"
	"box/internal/sandbox"
)

// Only a change of which hosts have rules breaks a running machine: msb trusts
// the proxy's CA for the hosts that had rules when the machine was created.
func TestMachineRulesWarning(t *testing.T) {
	gl := map[string]policy.Host{"gitlab.corp": {Service: "gitlab"}}
	both := map[string]policy.Host{"gitlab.corp": {Service: "gitlab"}, "registry.npmjs.org": {Service: "npm"}}
	if w := machineRulesWarning(gl, map[string]policy.Host{"gitlab.corp": {Service: "gitlab", ReadOnly: true}}, []string{"box-machine-1"}); w != "" {
		t.Errorf("те же хосты: %q", w)
	}
	if w := machineRulesWarning(gl, both, nil); w != "" {
		t.Errorf("нет работающих машин: %q", w)
	}
	w := machineRulesWarning(both, gl, []string{"box-machine-1"})
	if !strings.Contains(w, "registry.npmjs.org") || !strings.Contains(w, "box-machine-1") || strings.Contains(w, "gitlab.corp") {
		t.Errorf("предупреждение: %q", w)
	}
}

func TestStartPolicyOnlyWithRules(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Правила приходят из профиля: встроенный GitLab из дефолта ушёл.
	if err := os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755); err != nil {
		t.Fatal(err)
	}
	profile := "dns: {corp: 10.0.0.53}\nservices:\n  gitlab: {kind: gitlab, host: gitlab.example.corp, description: GitLab, dns: corp, secret: gitlab, env: GITLAB_TOKEN, headers: [Authorization], modes: [box, task, machine], deny: [\"* /api/v4/personal_access_tokens*\"]}\n"
	if err := os.WriteFile(config.ProfilePath(), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	ask := sandbox.Session{Mode: "untrusted", Agent: "claude"}
	finish, err := startPolicy(cfg, &ask)
	if err != nil {
		t.Fatal(err)
	}
	finish(nil)
	if ask.Policy != nil {
		t.Error("ask: правил нет, прокси не нужен")
	}

	s := sandbox.Session{Mode: "box", Agent: "claude"}
	finish, err = startPolicy(cfg, &s)
	if err != nil {
		t.Fatal(err)
	}
	if s.Policy == nil || s.Name == "" {
		t.Fatalf("box: правила GitLab по умолчанию, нужен прокси: %+v", s)
	}
	if _, err := os.Stat(s.Policy.CACert); err != nil {
		t.Errorf("CA прокси: %v", err)
	}
	// The proxy answers, and only with the password.
	c, err := net.Dial("tcp", s.Policy.Addr)
	if err != nil {
		t.Fatal(err)
	}
	c.Write([]byte("CONNECT 127.0.0.1:443 HTTP/1.1\r\nHost: 127.0.0.1:443\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	c.Close()
	if err != nil || resp.StatusCode != http.StatusProxyAuthRequired {
		t.Errorf("без пароля: %v %v", resp, err)
	}
	finish(nil)
	if c, err := net.DialTimeout("tcp", s.Policy.Addr, time.Second); err == nil {
		c.Close()
		t.Error("после сессии прокси должен закрыться")
	}
}

func TestPolicyLogRotatesBySizeAndFollowsOtherProcess(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l, err := openPolicyLog()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.max = 100
	line := strings.Repeat("x", 60) + "\n"
	for range 5 {
		if _, err := l.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	prev, err := os.ReadFile(policyLogPath() + ".1")
	if err != nil || len(prev) == 0 {
		t.Fatalf("нет policy.log.1: %v", err)
	}
	cur, _ := os.ReadFile(policyLogPath())
	if len(cur) > 200 {
		t.Errorf("файл не ограничен: текущий %d, прошлый %d", len(cur), len(prev))
	}
	// Another process moves the file: the next line goes to the new one.
	if err := os.Rename(policyLogPath(), policyLogPath()+".2"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(policyLogPath())
	if err != nil || string(got) != "after\n" {
		t.Errorf("новый policy.log = %q, %v", got, err)
	}
}
