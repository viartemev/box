package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"box/internal/config"
	"box/internal/sandbox"
)

func TestSecretsOfListsEachSecretOnce(t *testing.T) {
	cfg := &config.Config{Services: map[string]config.Service{
		"anthropic":    {Secret: "claude"},
		"anthropic-pi": {Secret: "claude"},
		"gitlab":       {Secret: "gitlab"},
		"open":         {},
	}}
	want := []secretUse{
		{"claude", []string{"anthropic", "anthropic-pi"}},
		{"gitlab", []string{"gitlab"}},
	}
	for range 20 { // map order is random; the result must not be
		if got := secretsOf(cfg); !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestStaleImagesAreDetected(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &config.Config{
		Agents:  map[string]config.Agent{"claude": {Image: "box-claude:latest"}, "codex": {Image: "box-codex:latest"}},
		Machine: config.Machine{Image: "box-machine:latest", Agents: []string{"claude", "codex"}},
	}
	if !staleImage(cfg, "box-claude:latest") {
		t.Error("без отметки о сборке образ считается устаревшим")
	}
	if err := markImagesBuilt(cfg, "box-codex:latest"); err != nil {
		t.Fatal(err)
	}
	// Each image has its own mark: building codex says nothing about claude.
	if staleImage(cfg, "box-codex:latest") || !staleImage(cfg, "box-claude:latest") {
		t.Error("отметка codex: codex актуален, claude — нет")
	}
	if err := markImagesBuilt(cfg, "box-claude:latest", "box-machine:latest"); err != nil {
		t.Fatal(err)
	}
	for _, img := range []string{"box-claude:latest", "box-codex:latest", "box-machine:latest"} {
		if staleImage(cfg, img) {
			t.Errorf("%s собран из этих же исходников — актуален", img)
		}
	}
	// The bb machine Dockerfile is generated from machine.agents: another list is another image.
	cfg.Machine.Agents = []string{"claude"}
	if !staleImage(cfg, "box-machine:latest") || staleImage(cfg, "box-claude:latest") {
		t.Error("другие machine.agents — устарел только образ машины")
	}
	os.WriteFile(imagesStamp(), []byte("box-codex:latest старый-хэш\n"), 0o600)
	if !staleImage(cfg, "box-codex:latest") {
		t.Error("другой хэш — образ устарел")
	}
}

// box doctor must work whatever the default agent is: pi's service cuts a
// prefix off the secret, and a fake value without it failed the probe.
func TestDoctorProbeBuildsForEveryAgent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for agent := range cfg.Agents {
		cfg.DefaultAgent = agent
		env := probeAuthEnv(cfg)
		plan, err := sandbox.Build(cfg, sandbox.Session{Mode: "untrusted", Agent: agent, Workdir: t.TempDir(), Env: env}, doctorSecrets(cfg))
		if err != nil {
			t.Errorf("%s: %v", agent, err)
			continue
		}
		// codex-auth.sh in the image stops the VM without the login's variables.
		if agent == "codex" {
			for _, want := range []string{"BOX_CODEX_ID_TOKEN=", "BOX_CODEX_ACCOUNT_ID="} {
				if !slices.ContainsFunc(append(plan.Args, plan.Env...), func(a string) bool { return strings.Contains(a, want) }) {
					t.Errorf("codex: в пробе нет %s… — codex-auth.sh остановит VM", want)
				}
			}
		}
		for _, a := range plan.Args {
			if strings.Contains(a, doctorSecret) {
				t.Errorf("%s: значение секрета в аргументах msb: %s", agent, a)
			}
		}
	}
}

func TestKVMAccess(t *testing.T) {
	dir := t.TempDir()
	if err := kvmAccess(filepath.Join(dir, "kvm")); err == nil || !strings.Contains(err.Error(), "нужен Linux с KVM") {
		t.Errorf("нет устройства: %v", err)
	}
	dev := filepath.Join(dir, "dev")
	os.WriteFile(dev, nil, 0o600)
	if err := kvmAccess(dev); err != nil {
		t.Errorf("есть доступ: %v", err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root открывает файл и без прав")
	}
	os.Chmod(dev, 0o400)
	if err := kvmAccess(dev); err == nil || !strings.Contains(err.Error(), "группу kvm") {
		t.Errorf("только чтение: %v", err)
	}
}

// An agent whose LLM has no secret (a local model) gets no placeholder in the
// VM. The probe then checks only the allowlist instead of failing on UNKNOWN.
func TestDoctorProbeWithoutLLMSecret(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	env := probeEnv(cfg)
	if env == "" || !strings.Contains(probeScript(env), "printenv "+env) {
		t.Fatalf("у агента по умолчанию с секретом проба не смотрит заглушку: %q", probeScript(env))
	}
	cfg.Services["local"] = config.Service{Host: "llm.example.com", DNS: "public"}
	a := cfg.Agents[cfg.DefaultAgent]
	a.LLM = "local"
	cfg.Agents[cfg.DefaultAgent] = a
	if env := probeEnv(cfg); env != "" || strings.Contains(probeScript(env), "printenv") {
		t.Errorf("LLM без секрета: env %q, проба %q", env, probeScript(env))
	}

	for name, tc := range map[string]struct {
		out, env string
		ok       bool
	}{
		"placeholder, blocked":  {"PLACEHOLDER\nBLOCKED\n", "CLAUDE_CODE_OAUTH_TOKEN", true},
		"leak":                  {"LEAK\nBLOCKED\n", "CLAUDE_CODE_OAUTH_TOKEN", false},
		"no placeholder":        {"UNKNOWN:\nBLOCKED\n", "CLAUDE_CODE_OAUTH_TOKEN", false},
		"open":                  {"PLACEHOLDER\nOPEN\n", "CLAUDE_CODE_OAUTH_TOKEN", false},
		"no secret, blocked":    {"BLOCKED\n", "", true},
		"no secret, open":       {"OPEN\n", "", false},
		"no secret, no verdict": {"msb: error\n", "", false},
	} {
		if err := probeVerdict(tc.out, tc.env, nil); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// box doctor checks what is in use: the default agent and agents whose image is
// built. A login shared by two agents (Claude for claude and pi) marks neither.
func TestAgentsInUse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DefaultAgent = "codex"
	used, unused := agentsInUse(cfg, nil)
	if strings.Join(used, ",") != "codex" || strings.Join(unused, ",") != "claude,pi" {
		t.Errorf("по умолчанию codex: используются %v, нет %v", used, unused)
	}
	used, unused = agentsInUse(cfg, []string{"pi"})
	if strings.Join(used, ",") != "codex,pi" || strings.Join(unused, ",") != "claude" {
		t.Errorf("собран образ pi: используются %v, нет %v", used, unused)
	}
}

// What box setup chose for box task lands in box.d/task.yaml and takes effect.
func TestTaskFileWritesForkNamespace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := updateBoxd(taskFile(), "# x\n", func(u *userTask) error { u.Task.ForkNamespace = "ivanov"; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Task.ForkNamespace != "ivanov" || cfg.Task.CheckTarget() != nil {
		t.Errorf("task: %+v", cfg.Task)
	}
	cfg, err = updateBoxd(taskFile(), "# x\n", func(u *userTask) error { u.Task.ForkNamespace, u.Task.PushToProject = "", true; return nil })
	if err != nil || cfg.Task.ForkNamespace != "" || !cfg.Task.PushToProject {
		t.Errorf("push_to_project: %+v %v", cfg.Task, err)
	}
}

func TestSetupNext(t *testing.T) {
	for _, tc := range []struct {
		agents   []string
		later    map[string]string
		problems []string
		want     string
		failed   bool
	}{
		{[]string{"claude"}, nil, []string{"DNS: offline"}, "DNS: offline", true},
		{nil, nil, nil, "box setup", false},
		{[]string{"claude"}, map[string]string{"agent:claude": "claude"}, nil, "box login claude", false},
		{[]string{"claude"}, nil, nil, "box ask", false},
	} {
		var out strings.Builder
		err := setupNext(&out, tc.agents, "claude", tc.later, tc.problems)
		if (err != nil) != tc.failed {
			t.Fatalf("unexpected result: %v", err)
		}
		got := out.String()
		if err != nil {
			if strings.Contains(got, "box ask") {
				t.Fatal(got)
			}
			got = err.Error()
		}
		if !strings.Contains(got, tc.want) {
			t.Fatal(got)
		}
	}
}
