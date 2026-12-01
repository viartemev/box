package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"box/internal/sandbox"
)

func TestHistoryVolumePerSession(t *testing.T) {
	cfg := testConfig(t)
	project := t.TempDir()
	want, err := sandbox.StateVolume("claude", project)
	if err != nil {
		t.Fatal(err)
	}

	s := sandbox.Session{Mode: "box", Agent: "claude", Workdir: project}
	release := historyVolume(cfg, &s, false)
	if s.State != want {
		t.Fatalf("box: том %q, ожидали %q", s.State, want)
	}
	// A second session in the same project with the same agent: msb would refuse
	// to start it with the volume attached elsewhere, so it goes without one.
	second := sandbox.Session{Mode: "untrusted", Agent: "claude", Workdir: project}
	historyVolume(cfg, &second, false)()
	if second.State != "" {
		t.Errorf("том занят, а выдан второй сессии: %q", second.State)
	}
	release()
	again := sandbox.Session{Mode: "untrusted", Agent: "claude", Workdir: project}
	historyVolume(cfg, &again, false)()
	if again.State != want {
		t.Errorf("ask после освобождения: %q", again.State)
	}

	for name, s := range map[string]sandbox.Session{
		"--fresh": {Mode: "box", Agent: "claude", Workdir: project},
		"task":    {Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "x"},
	} {
		historyVolume(cfg, &s, name == "--fresh")()
		if s.State != "" {
			t.Errorf("%s: том %q, ожидали без истории", name, s.State)
		}
	}
	if locks, _ := filepath.Glob(filepath.Join(stateDir(), sandbox.StatePrefix+"*.lock")); len(locks) != 1 {
		t.Errorf("файлы блокировок истории: %v, ожидали один — проекта", locks)
	}
	a := cfg.Agents["codex"]
	a.State = nil
	cfg.Agents["codex"] = a
	s = sandbox.Session{Mode: "box", Agent: "codex", Workdir: project}
	historyVolume(cfg, &s, false)()
	if s.State != "" {
		t.Errorf("агент без state получил том %q", s.State)
	}
}

// --docker in box keeps the project's images for the next session; task, ask,
// a background session and --fresh get the disk that dies with the VM.
func TestDockerCachePerProject(t *testing.T) {
	cfg := testConfig(t)
	wrongSize := ""
	defer func(f func(string, string) error) { checkVolumeSize = f }(checkVolumeSize)
	checkVolumeSize = func(name, size string) error {
		if name == wrongSize {
			return errors.New("другой размер")
		}
		return nil
	}
	project := t.TempDir()
	want, err := sandbox.DockerVolume(project)
	if err != nil {
		t.Fatal(err)
	}
	s := sandbox.Session{Mode: "box", Agent: "claude", Workdir: project, Docker: true}
	release := dockerCache(cfg, &s, false)
	if s.DockerCache != want {
		t.Fatalf("box --docker: том %q, ожидали %q", s.DockerCache, want)
	}
	second := sandbox.Session{Mode: "box", Agent: "codex", Workdir: project, Docker: true}
	dockerCache(cfg, &second, false)()
	if second.DockerCache != "" {
		t.Errorf("том занят, а выдан второй сессии: %q", second.DockerCache)
	}
	release()
	// msb refuses a volume of another size: the session goes with the VM's own disk.
	wrongSize = want
	resized := sandbox.Session{Mode: "box", Agent: "claude", Workdir: project, Docker: true}
	dockerCache(cfg, &resized, false)()
	if resized.DockerCache != "" {
		t.Errorf("том другого размера подключён: %q", resized.DockerCache)
	}
	wrongSize = ""
	for name, s := range map[string]sandbox.Session{
		"без --docker": {Mode: "box", Agent: "claude", Workdir: project},
		"--fresh":      {Mode: "box", Agent: "claude", Workdir: project, Docker: true},
		"untrusted":    {Mode: "untrusted", Agent: "claude", Workdir: project, Docker: true},
		"task":         {Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "x", Docker: true},
	} {
		dockerCache(cfg, &s, name == "--fresh")()
		if s.DockerCache != "" {
			t.Errorf("%s: том %q, ожидали диск самой VM", name, s.DockerCache)
		}
	}
}

func TestStateRmMatches(t *testing.T) {
	project := t.TempDir()
	name, _ := sandbox.StateVolume("claude", project)
	real, _ := filepath.EvalSymlinks(project)
	v := sandbox.StateInfo{Name: name, Agent: "claude", Project: real}
	other := sandbox.StateInfo{Name: "box-state-claude-ffffffffffff", Agent: "claude", Project: "/elsewhere"}
	for _, target := range []string{project, name, "--all"} {
		if !stateMatches(v, target) {
			t.Errorf("%s: том проекта не выбран", target)
		}
	}
	if stateMatches(other, project) {
		t.Error("выбран том другого проекта")
	}
	// The project's Docker volume goes with its history.
	docker, _ := sandbox.DockerVolume(project)
	if !stateMatches(sandbox.StateInfo{Name: docker, Docker: true}, project) {
		t.Error("box clean state <папка> не выбрал том Docker проекта")
	}
	// The project folder is gone: the path recorded in the lock file still finds it.
	gone := sandbox.StateInfo{Name: "box-state-claude-eeeeeeeeeeee", Project: "/nonexistent/project"}
	if !stateMatches(gone, "/nonexistent/project") || stateMatches(gone, "/nonexistent/other") {
		t.Error("удалённая папка проекта: выбор по сохранённому пути")
	}
}

// The hooks run for real, as in the image (sh, cp, find, jq), on a temp home.
func runHook(t *testing.T, script string, env ...string) {
	t.Helper()
	cmd := exec.Command("sh", "../../images/base/"+script)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "BOX_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("%s: %v: %s", script, err, out)
	}
}

func TestStateHookLinksIntoVolume(t *testing.T) {
	home, vol := t.TempDir(), t.TempDir()
	// The image already has a folder there, and the volume has an older session.
	os.MkdirAll(filepath.Join(home, ".claude", "projects", "-work"), 0o755)
	os.WriteFile(filepath.Join(home, ".claude", "projects", "-work", "image.jsonl"), []byte("image"), 0o644)
	os.WriteFile(filepath.Join(home, ".claude", "projects", "-work", "old.jsonl"), []byte("image copy"), 0o644)
	os.MkdirAll(filepath.Join(vol, ".claude", "projects", "-work"), 0o755)
	os.WriteFile(filepath.Join(vol, ".claude", "projects", "-work", "old.jsonl"), []byte("saved"), 0o644)
	env := []string{"HOME=" + home, "BOX_STATE_DIR=" + vol, "BOX_STATE=~/.claude/projects:~/.x/sessions:/etc/evil"}
	runHook(t, "box-state.sh", env...)
	runHook(t, "box-state.sh", env...) // a restarted VM finds the links already there
	for rel, target := range map[string]string{".claude/projects": ".claude/projects", ".x/sessions": ".x/sessions"} {
		got, err := os.Readlink(filepath.Join(home, rel))
		if err != nil || got != filepath.Join(vol, target) {
			t.Errorf("%s → %q, %v", rel, got, err)
		}
	}
	for rel, want := range map[string]string{"-work/old.jsonl": "saved", "-work/image.jsonl": "image"} {
		if data, _ := os.ReadFile(filepath.Join(vol, ".claude", "projects", rel)); string(data) != want {
			t.Errorf("%s: %q, ожидали %q", rel, data, want)
		}
	}
	// Without a volume nothing changes.
	bare := t.TempDir()
	runHook(t, "box-state.sh", "HOME="+bare, "BOX_STATE=~/.claude/projects")
	if _, err := os.Lstat(filepath.Join(bare, ".claude")); err == nil {
		t.Error("без тома хук создал папки")
	}
}

// The personal layer is copied before box-services: the block about services
// is appended to the layer's CLAUDE.md, not overwritten by it.
func TestHomeHookCopiesLayerUnderServicesBlock(t *testing.T) {
	needTools(t, "jq")
	home, layers := t.TempDir(), t.TempDir()
	// What the image has.
	os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"permissions":{"defaultMode":"bypassPermissions"},"includeCoAuthoredBy":true}`), 0o644)
	// The layer.
	layer := filepath.Join(layers, "claude")
	for rel, content := range map[string]string{
		".claude/CLAUDE.md":          "# мои правила\n",
		".claude/settings.json":      `{"permissions":{"allow":["Bash(make:*)"]},"hooks":{"Stop":[]},"includeCoAuthoredBy":false}`,
		".claude/commands/review.md": "review",
		".gitconfig":                 "[user]\n\tname = me\n",
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(layer, rel)), 0o755)
		os.WriteFile(filepath.Join(layer, rel), []byte(content), 0o644)
	}
	os.MkdirAll(filepath.Join(layer, ".claude", "skills", "empty"), 0o755)

	runHook(t, "box-home.sh", "HOME="+home, "BOX_HOME_LAYERS="+layers)
	runHook(t, "box-services.sh", "HOME="+home, "BOX_MODE=box", "BOX_INSTRUCTIONS=~/.claude/CLAUDE.md")

	data, _ := os.ReadFile(filepath.Join(home, ".claude", "CLAUDE.md"))
	if text := string(data); !strings.HasPrefix(text, "# мои правила\n") || strings.Count(text, "box:services:end") != 1 {
		t.Errorf("CLAUDE.md:\n%s", text)
	}
	var settings struct {
		Permissions struct {
			DefaultMode string   `json:"defaultMode"`
			Allow       []string `json:"allow"`
		} `json:"permissions"`
		Hooks    map[string]any `json:"hooks"`
		CoAuthor bool           `json:"includeCoAuthoredBy"`
	}
	data, _ = os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("settings.json: %v: %s", err, data)
	}
	if settings.Permissions.DefaultMode != "bypassPermissions" || len(settings.Permissions.Allow) != 1 || settings.Hooks == nil || settings.CoAuthor {
		t.Errorf("settings.json не слит с образом: %s", data)
	}
	for _, rel := range []string{".claude/commands/review.md", ".gitconfig", ".claude/skills/empty"} {
		if _, err := os.Stat(filepath.Join(home, rel)); err != nil {
			t.Error(err)
		}
	}
	// The agent changes its copy; the layer stays as it was.
	os.WriteFile(filepath.Join(home, ".claude", "commands", "review.md"), []byte("changed"), 0o644)
	if data, _ := os.ReadFile(filepath.Join(layer, ".claude", "commands", "review.md")); string(data) != "review" {
		t.Errorf("слой изменился: %q", data)
	}
}
