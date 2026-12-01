package sandbox

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestStateVolumeOnlyWithWorkdir(t *testing.T) {
	cfg := testConfig(t)
	mount := "box-state-claude-0123456789ab:" + GuestState + ":kind=disk,size=" + stateSize
	for _, mode := range []string{"untrusted", "box"} {
		p, err := Build(cfg, Session{Mode: mode, Agent: "claude", Workdir: t.TempDir(), State: "box-state-claude-0123456789ab"}, fakeSecrets)
		if err != nil {
			t.Fatal(err)
		}
		if !hasPair(p.Args, "--mount-named", mount) {
			t.Errorf("%s: том истории не подключён: %v", mode, p.Args)
		}
		if v, _ := envOf(p.Args, "BOX_STATE"); v != "~/.claude/projects" {
			t.Errorf("%s: BOX_STATE=%q", mode, v)
		}
		if v, _ := envOf(p.Args, "BOX_STATE_DIR"); v != GuestState {
			t.Errorf("%s: BOX_STATE_DIR=%q", mode, v)
		}
	}
	noState := func(what string, args []string) {
		t.Helper()
		if _, ok := envOf(args, "BOX_STATE"); ok || slices.Contains(args, "--mount-named") {
			t.Errorf("%s: истории быть не должно: %v", what, args)
		}
	}
	// --fresh and a busy volume: box passes no volume.
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	noState("без тома", p.Args)
	// task is always clean, even if a volume slipped through.
	p, err = Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "fix", State: "box-state-claude-0123456789ab"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	noState("task", p.Args)
	// An agent without state paths gets no volume.
	a := cfg.Agents["codex"]
	a.State = nil
	cfg.Agents["codex"] = a
	p, err = Build(cfg, Session{Mode: "box", Agent: "codex", Workdir: t.TempDir(), State: "box-state-codex-0123456789ab"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	noState("агент без state", p.Args)
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 1}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	noState("машина", m.Args)
}

func TestStateVolumeNameIsStablePerProjectAndAgent(t *testing.T) {
	dir := t.TempDir()
	a, err := StateVolume("claude", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^box-state-claude-[0-9a-f]{12}$`).MatchString(a) {
		t.Errorf("имя тома: %q", a)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, same := range []string{dir, dir + "/", link, filepath.Join(dir, "sub", "..")} {
		if b, _ := StateVolume("claude", same); b != a {
			t.Errorf("%s: %q, ожидали %q — тот же проект", same, b, a)
		}
	}
	if b, _ := StateVolume("claude", t.TempDir()); b == a {
		t.Error("другой проект получил тот же том")
	}
	if b, _ := StateVolume("codex", dir); b == a || !strings.HasSuffix(b, a[len("box-state-claude"):]) {
		t.Errorf("другой агент: %q", b)
	}
}

func TestStateVolumeIsExclusive(t *testing.T) {
	state, project := t.TempDir(), t.TempDir()
	a, release, err := AcquireState(state, "claude", project)
	if err != nil || a == "" {
		t.Fatalf("первая сессия: %q, %v", a, err)
	}
	if b, _, _ := AcquireState(state, "claude", project); b != "" {
		t.Errorf("том уже подключён к другой сессии, а выдан снова: %q", b)
	}
	if b, relB, _ := AcquireState(state, "codex", project); b == "" {
		t.Error("у другого агента свой том")
	} else {
		relB()
	}
	real, _ := filepath.EvalSymlinks(project)
	infos, err := stateInfos([]byte(`[{"name":"`+a+`","used_bytes":2048},{"name":"box-go-cache-1"}]`), state)
	if err != nil || len(infos) != 1 || infos[0].Project != real || infos[0].Agent != "claude" || infos[0].Used != 2048 {
		t.Errorf("box state ls: %+v %v", infos, err)
	}
	release()
	if b, rel, _ := AcquireState(state, "claude", project); b != a {
		t.Errorf("освобождённый том не выдан снова: %q", b)
	} else {
		rel()
	}
	if err := RemoveState(state, "box-go-cache-1"); err == nil {
		t.Error("box clean state удалил бы чужой том")
	}
}

func TestDockerVolumeIsPerProject(t *testing.T) {
	state, project := t.TempDir(), t.TempDir()
	a, release, err := AcquireDocker(state, project)
	if err != nil || !regexp.MustCompile(`^box-docker-[0-9a-f]{12}$`).MatchString(a) {
		t.Fatalf("первая сессия: %q, %v", a, err)
	}
	if h, _ := StateVolume("claude", project); !strings.HasSuffix(h, a[len(DockerPrefix)-1:]) {
		t.Errorf("том Docker %q и история %q одного проекта — с разным хэшем", a, h)
	}
	if b, _, _ := AcquireDocker(state, project); b != "" {
		t.Errorf("том уже подключён к другой сессии, а выдан снова: %q", b)
	}
	if b, rel, _ := AcquireDocker(state, t.TempDir()); b == "" || b == a {
		t.Errorf("другой проект: %q", b)
	} else {
		rel()
	}
	real, _ := filepath.EvalSymlinks(project)
	infos, err := stateInfos([]byte(`[{"name":"`+a+`","used_bytes":4096},{"name":"box-go-cache-1"}]`), state)
	if err != nil || len(infos) != 1 || !infos[0].Docker || infos[0].Agent != "" || infos[0].Project != real {
		t.Errorf("box state ls: %+v %v", infos, err)
	}
	release()
}

func TestVolumeSize(t *testing.T) {
	ls := []byte(`[{"name":"box-docker-a","capacity_bytes":21474836480},{"name":"box-docker-b","capacity_bytes":1073741824}]`)
	if err := volumeSize(ls, "box-docker-a", "20G"); err != nil {
		t.Errorf("тот же размер: %v", err)
	}
	if err := volumeSize(ls, "box-docker-new", "20G"); err != nil {
		t.Errorf("тома ещё нет: %v", err)
	}
	if err := volumeSize(ls, "box-docker-b", "20G"); err == nil || !strings.Contains(err.Error(), "размером 1G, а запрошен 20G") {
		t.Errorf("другой размер: %v", err)
	}
	if sizeBytes("512M") != 512<<20 || sizeBytes("x") != 0 {
		t.Error("sizeBytes")
	}
}

func TestDockerDisk(t *testing.T) {
	cfg := testConfig(t)
	disk := "/var/lib/docker:kind=disk,size=" + cfg.Resources.DockerDisk
	vol := "box-docker-0123456789ab"
	for _, c := range []struct {
		what  string
		s     Session
		flag  string
		value string
	}{
		{"том проекта", Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), Docker: true, DockerCache: vol}, "--mount-named", vol + ":" + disk},
		{"том занят", Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), Docker: true}, "--mount-owned", disk},
		{"task всегда с чистого листа", Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "x", Docker: true, DockerCache: vol}, "--mount-owned", disk},
	} {
		p, err := Build(cfg, c.s, fakeSecrets)
		if err != nil {
			t.Fatal(err)
		}
		if !hasPair(p.Args, c.flag, c.value) {
			t.Errorf("%s: нет %s %s: %v", c.what, c.flag, c.value, p.Args)
		}
		if v, _ := envOf(p.Args, "BOX_DOCKER"); v != "1" {
			t.Errorf("%s: BOX_DOCKER=%q", c.what, v)
		}
	}
}

func writeLayer(t *testing.T, agent string, files map[string]string) string {
	t.Helper()
	dir := HomeLayer(agent)
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestHomeLayerMountedReadOnly(t *testing.T) {
	cfg := testConfig(t)
	p, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := envOf(p.Args, "BOX_HOME_LAYERS"); ok {
		t.Error("без папки слоя ничего не монтируется")
	}
	dir := writeLayer(t, "claude", map[string]string{
		".claude/CLAUDE.md":              "# мои правила\n",
		".claude/settings.json":          `{"hooks":{"Stop":[]}}`,
		".claude/commands/review.md":     "review",
		".claude/skills/x/SKILL.md":      "skill",
		".claude/projects-notes/keep.md": "не путь истории",
	})
	real, _ := filepath.EvalSymlinks(dir)
	want := real + ":" + GuestHome + "/claude:ro,uid=1000,gid=1000"
	for _, mode := range []string{"untrusted", "box", "task"} {
		p, err := Build(cfg, Session{Mode: mode, Agent: "claude", Workdir: t.TempDir(), Repo: "g/p", Prompt: "x"}, fakeSecrets)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if !hasPair(p.Args, "-v", want) {
			t.Errorf("%s: слой не смонтирован только на чтение: %v", mode, p.Args)
		}
		if v, _ := envOf(p.Args, "BOX_HOME_LAYERS"); v != GuestHome {
			t.Errorf("%s: BOX_HOME_LAYERS=%q", mode, v)
		}
	}
	// Another agent's layer stays out of the session.
	writeLayer(t, "codex", map[string]string{".codex/AGENTS.md": "x"})
	p, _ = Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if strings.Contains(strings.Join(p.Args, "\n"), GuestHome+"/codex") {
		t.Error("слой codex попал в сессию claude")
	}
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 1}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(m.Args, "-v", want) {
		t.Errorf("машина: нет слоя claude: %v", m.Args)
	}
}

func TestHomeLayerRefused(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir string){
		"симлинк наружу": func(t *testing.T, dir string) {
			os.Symlink(filepath.Join(os.Getenv("HOME"), ".ssh"), filepath.Join(dir, ".ssh"))
		},
		"секрет сессии": func(t *testing.T, dir string) {
			os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"env":{"T":"real-claude"}}`), 0o644)
		},
		"файл входа": func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, ".claude"), 0o755)
			os.WriteFile(filepath.Join(dir, ".claude", ".credentials.json"), []byte(`{}`), 0o644)
		},
		"папка истории": func(t *testing.T, dir string) {
			os.MkdirAll(filepath.Join(dir, ".claude", "projects", "-work"), 0o755)
			os.WriteFile(filepath.Join(dir, ".claude", "projects", "-work", "s.jsonl"), []byte(`{}`), 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			dir := writeLayer(t, "claude", map[string]string{"CLAUDE.md": "ok"})
			if _, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err != nil {
				t.Fatal(err)
			}
			setup(t, dir)
			if _, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err == nil || !strings.Contains(err.Error(), "личный слой") {
				t.Errorf("слой принят: %v", err)
			}
		})
	}
	t.Run("слой — симлинк", func(t *testing.T) {
		cfg := testConfig(t)
		os.MkdirAll(filepath.Dir(HomeLayer("claude")), 0o755)
		os.Symlink(t.TempDir(), HomeLayer("claude"))
		if _, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err == nil {
			t.Error("слой-симлинк принят")
		}
	})
}

// The built-in agents keep their history; it must not overlap what box writes anew.
func TestBuiltInAgentsHaveState(t *testing.T) {
	cfg := testConfig(t)
	for name, want := range map[string]string{"claude": "~/.claude/projects", "codex": "~/.codex/sessions", "pi": "~/.pi/agent/sessions"} {
		if !slices.Equal(cfg.Agents[name].State, []string{want}) {
			t.Errorf("%s: state=%v", name, cfg.Agents[name].State)
		}
	}
}
