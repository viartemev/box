package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"box/internal/config"
	"box/internal/sandbox"
)

// Parallel sessions get different cache volumes of a toolchain; ask gets none.
func TestToolchainCachesForParallelSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "box")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "box.yaml"), []byte("services: {npm: {modes: [box, ask]}}\n"), 0o644)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	session := func(mode string) (*sandbox.Session, func()) {
		s := &sandbox.Session{Mode: mode, Agent: "claude"}
		return s, toolchainCaches(cfg, s)
	}
	a, relA := session("box")
	b, relB := session("box")
	defer relB()
	if a.ToolchainCaches["npm"] != "box-npm-cache-1" || b.ToolchainCaches["npm"] != "box-npm-cache-2" {
		t.Fatalf("тома npm: %v и %v", a.ToolchainCaches, b.ToolchainCaches)
	}
	if _, ok := a.ToolchainCaches["pip"]; ok {
		t.Error("выключенному pip выдан том")
	}
	c, relC := session("box")
	if len(c.ToolchainCaches) != 0 {
		t.Errorf("все тома заняты, а выдан %v", c.ToolchainCaches)
	}
	relC()
	relA()
	d, relD := session("box")
	defer relD()
	if d.ToolchainCaches["npm"] != "box-npm-cache-1" {
		t.Errorf("освобождённый том не выдан: %v", d.ToolchainCaches)
	}
	ask, relAsk := session("untrusted")
	defer relAsk()
	if len(ask.ToolchainCaches) != 0 {
		t.Errorf("ask получил кеш: %v", ask.ToolchainCaches)
	}
}

func TestPortFlagRepeats(t *testing.T) {
	fs := flag.NewFlagSet("box", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var ports portList
	fs.Var(&ports, "port", "")
	if err := fs.Parse([]string{"--port", "8080", "--port", "3000:80", "dir"}); err != nil {
		t.Fatal(err)
	}
	if want := (portList{{Host: 8080, Guest: 8080}, {Host: 3000, Guest: 80}}); !slices.Equal(ports, want) || fs.Arg(0) != "dir" {
		t.Errorf("got %v %v", ports, fs.Args())
	}
	if err := fs.Parse([]string{"--port", "0.0.0.0:8080:80"}); err == nil {
		t.Error("адрес привязки должен быть отвергнут")
	}
}

func exitWith(t *testing.T, code int) error {
	t.Helper()
	// This test binary runs itself as the failing process: a real *exec.ExitError
	// needs a real process exit, and a shell only to fake one is not worth it.
	cmd := exec.Command(os.Args[0], "-test.run=^TestExitHelper$")
	cmd.Env = append(os.Environ(), "BOX_EXIT_HELPER="+strconv.Itoa(code))
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != code {
		t.Fatalf("хелпер с кодом %d: %v", code, err)
	}
	return err
}

// TestExitHelper is the process exitWith starts; without BOX_EXIT_HELPER it is
// an ordinary passing test.
func TestExitHelper(t *testing.T) {
	code, err := strconv.Atoi(os.Getenv("BOX_EXIT_HELPER"))
	if err != nil {
		return
	}
	os.Exit(code)
}

// The agent's exit code is passed on without box's own line about it; a
// signal is 128+N.
func TestExitStatus(t *testing.T) {
	agent := exitWith(t, 3)
	killed := exec.Command("sh", "-c", "kill -TERM $$").Run()
	for _, tc := range []struct {
		name string
		err  error
		code int
		msg  string
	}{
		{"ok", nil, 0, ""},
		{"агент вышел с 3", agent, 3, ""},
		{"агент убит SIGTERM", killed, 143, ""},
		{"git внутри box", fmt.Errorf("git diff: %w", agent), 3, "git diff: exit status 3"},
		{"ошибка box", errors.New("нет агента"), 1, "нет агента"},
	} {
		if code, msg := exitStatus(tc.err); code != tc.code || msg != tc.msg {
			t.Errorf("%s: %d %q, ждали %d %q", tc.name, code, msg, tc.code, tc.msg)
		}
	}
}

func TestSessionEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		task bool
		want sessionOutcome
	}{
		{"task ok", nil, true, endRemove},
		{"task push failed", exitWith(t, 1), true, endKeep},
		{"agent failed, MR created", exitWith(t, taskPartialMR), true, endPartialMR},
		{"msb did not run", errors.New("wait: i/o"), true, endKeep},
		// Outside task mode the code is the agent's own: nothing to keep, no MR.
		{"box mode, agent exit 3", exitWith(t, taskPartialMR), false, endRemove},
		{"box mode ok", nil, false, endRemove},
	} {
		if got := sessionEnd(tc.err, tc.task); got != tc.want {
			t.Errorf("%s: %v, ждали %v", tc.name, got, tc.want)
		}
	}
}

// The script and box agree on the code only by convention: check it here.
func TestTaskPartialMRMatchesScript(t *testing.T) {
	data, err := os.ReadFile("../../images/base/box-task")
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("readonly EXIT_PARTIAL_MR=%d\n", taskPartialMR); !strings.Contains(string(data), want) {
		t.Errorf("в box-task нет %q", want)
	}
}

func TestFollowLogFileAndFlags(t *testing.T) {
	dir := t.TempDir()
	dnsLog := filepath.Join(dir, "dns.log")
	if err := os.WriteFile(dnsLog, []byte("[INFO] allow public api.anthropic.com\n[INFO] deny A evil.example.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := followLogFile(&out, dnsLog, 1, false, ""); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "[INFO] deny A evil.example." {
		t.Errorf("tail 1: %q", out.String())
	}

	policyLog := filepath.Join(dir, "policy.log")
	content := "2026-11-30T10:00:00Z box-task-1 gitlab.corp POST /api/v4/projects запрещено: read_only\n" +
		"2026-11-30T10:00:01Z box-task-2 gitlab.corp DELETE /api/v4/x запрещено: delete\n" +
		"2026-11-30T10:00:02Z box-task-1 gitlab.corp PUT /api/v4/y запрещено: read_only\n"
	if err := os.WriteFile(policyLog, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := followLogFile(&out, policyLog, 10, false, "box-task-1"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "box-task-2") || !strings.Contains(out.String(), "box-task-1") {
		t.Errorf("filter box-task-1: %q", out.String())
	}
	if got := countPolicyBlocks(policyLog, "box-task-1"); got != 2 {
		t.Errorf("countPolicyBlocks = %d, want 2", got)
	}

	if err := logs([]string{"--dns", "--policy"}); err == nil {
		t.Error("ожидалась ошибка при одновременных --dns и --policy")
	}
	if err := doctor([]string{"--net", "extra"}); err == nil {
		t.Error("ожидалась ошибка при лишнем аргументе doctor --net")
	}
}
