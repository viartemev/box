package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMount(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	for spec, want := range map[string]Mount{
		"~/Projects/proto":                {Host: "/Users/me/Projects/proto", Guest: "/mnt/proto"},
		"/src/proto:ro":                   {Host: "/src/proto", Guest: "/mnt/proto"},
		"/src/proto:rw":                   {Host: "/src/proto", Guest: "/mnt/proto", RW: true},
		"/src/proto:/home/agent/proto":    {Host: "/src/proto", Guest: "/home/agent/proto"},
		"/src/proto:/mnt/p/q:rw":          {Host: "/src/proto", Guest: "/mnt/p/q", RW: true},
		"/src/proto:/home/agent/src/p:ro": {Host: "/src/proto", Guest: "/home/agent/src/p"},
		"/src/proto/:/mnt/p/":             {Host: "/src/proto", Guest: "/mnt/p"},
	} {
		got, err := ParseMount(spec)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v; ждали %+v", spec, got, err, want)
		}
	}
	for _, bad := range []string{
		"", ":ro", "/src:rel/path", "/src:/etc/x", "/src:/mnt", "/src:/home/agent",
		"/src:/home/agent/.claude", "/src:/home/agent/.box/x", "/src:/mnt/../etc",
		"/src:/work", "/src:/opt/box/tools", "/a:/mnt/b:/mnt/c", "/a,b", "/src:/mnt/a,b", "/src:/mnt/x:rx",
	} {
		if m, err := ParseMount(bad); err == nil {
			t.Errorf("%q принят: %+v", bad, m)
		}
	}
}

func TestExtraMountReadOnly(t *testing.T) {
	cfg := testConfig(t)
	proto := t.TempDir()
	os.Mkdir(filepath.Join(proto, ".git"), 0o755)
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(),
		Mounts: []Mount{{Host: proto, Guest: "/mnt/proto"}}}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(proto)
	if !hasPair(p.Args, "-v", real+":/mnt/proto:ro,uid=1000,gid=1000") {
		t.Errorf("папка не смонтирована только на чтение: %v", p.Args)
	}
	if strings.Contains(strings.Join(p.Args, "\n"), "/mnt/proto/.git") {
		t.Error("в папке только на чтение .git отдельно не нужен")
	}
}

// A writable extra folder is protected like the working copy: its .git and
// nested ones are read-only, or the agent would run code on the host.
func TestExtraMountWritableKeepsGitReadOnly(t *testing.T) {
	cfg := testConfig(t)
	shared := t.TempDir()
	os.MkdirAll(filepath.Join(shared, ".git"), 0o755)
	os.MkdirAll(filepath.Join(shared, "sub", ".git"), 0o755)
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(),
		Mounts: []Mount{{Host: shared, Guest: "/home/agent/shared", RW: true}}}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(shared)
	for _, want := range []string{
		real + ":/home/agent/shared:uid=1000,gid=1000",
		filepath.Join(real, ".git") + ":/home/agent/shared/.git:ro,uid=1000,gid=1000",
		filepath.Join(real, "sub", ".git") + ":/home/agent/shared/sub/.git:ro,uid=1000,gid=1000",
	} {
		if !hasPair(p.Args, "-v", want) {
			t.Errorf("нет монтирования %s: %v", want, p.Args)
		}
	}
}

func TestExtraMountRefused(t *testing.T) {
	cfg := testConfig(t)
	home, _ := os.UserHomeDir()
	os.MkdirAll(filepath.Join(home, ".config", "box"), 0o755)
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	os.WriteFile(file, nil, 0o644)
	other := t.TempDir()
	cases := map[string]Session{
		"на запись в ask":            {Mode: "untrusted", Mounts: []Mount{{Host: dir, Guest: "/mnt/x", RW: true}}},
		"в task":                     {Mode: "task", Repo: "g/p", Prompt: "fix", Mounts: []Mount{{Host: dir, Guest: "/mnt/x"}}},
		"домашняя папка":             {Mode: "box", Mounts: []Mount{{Host: home, Guest: "/mnt/home"}}},
		"конфиг box":                 {Mode: "untrusted", Mounts: []Mount{{Host: filepath.Join(home, ".config"), Guest: "/mnt/c"}}},
		"файл, а не папка":           {Mode: "box", Mounts: []Mount{{Host: file, Guest: "/mnt/f"}}},
		"один путь в VM":             {Mode: "box", Mounts: []Mount{{Host: dir, Guest: "/mnt/x"}, {Host: other, Guest: "/mnt/x"}}},
		"вложенные пути в VM":        {Mode: "box", Mounts: []Mount{{Host: dir, Guest: "/mnt/x"}, {Host: other, Guest: "/mnt/x/y"}}},
		"системный путь в обход":     {Mode: "box", Mounts: []Mount{{Host: dir, Guest: "/etc"}}},
		"файлы агента в обход":       {Mode: "box", Mounts: []Mount{{Host: dir, Guest: "/home/agent/.claude"}}},
		"путь в VM с .. в обход":     {Mode: "box", Mounts: []Mount{{Host: dir, Guest: "/mnt/../etc"}}},
		"несуществующая папка хоста": {Mode: "box", Mounts: []Mount{{Host: filepath.Join(dir, "nope"), Guest: "/mnt/n"}}},
	}
	for what, s := range cases {
		s.Agent = "claude"
		if s.Workdir == "" && s.Mode != "task" {
			s.Workdir = t.TempDir()
		}
		if _, err := Build(cfg, s, fakeSecrets); err == nil {
			t.Errorf("%s: ожидался отказ", what)
		}
		// Check refuses early too, before the host is prepared.
		if err := Check(cfg, s); err == nil {
			t.Errorf("%s: Check пропустил то, что откажет Build", what)
		}
	}
	// Read-only extra folders are fine in ask.
	if _, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir(), Mounts: []Mount{{Host: dir, Guest: "/mnt/x"}}}, fakeSecrets); err != nil {
		t.Errorf("ask с папкой только на чтение: %v", err)
	}
}

func TestProfileServicesAdded(t *testing.T) {
	cfg := testConfig(t)
	p, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir(), Services: []string{"jira"}}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(p.Args, "--net-rule", "allow@jira.example.corp:tcp:443") {
		t.Errorf("ask: сервис профиля не добавлен: %v", p.Args)
	}
	// A service the mode already has is passed to msb once.
	p, err = Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), Services: []string{"gitlab"}}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for i := range p.Args {
		if p.Args[i] == "--secret" && strings.HasPrefix(p.Args[i+1], "GITLAB_TOKEN:") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("секрет GitLab передан %d раз", n)
	}
	if _, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), Services: []string{"sonar"}}, fakeSecrets); err == nil {
		t.Error("сервис не из конфига принят")
	}
}
