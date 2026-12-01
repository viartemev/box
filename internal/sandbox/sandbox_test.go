package sandbox

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"box/internal/config"
	"box/internal/keychain"
)

// testProfile stands for a company profile (catalog/*.yaml): GitLab and Jira
// on internal hosts. The built-in config alone has neither.
const testProfile = `
dns: {corp: 10.0.0.53}
services:
  gitlab: {kind: gitlab, host: gitlab.example.corp, description: GitLab, dns: corp, secret: gitlab, env: GITLAB_TOKEN, headers: [Authorization, PRIVATE-TOKEN], rotate: gitlab-pat, modes: [box, task, machine], deny: ["POST,PUT,PATCH,DELETE /api/v4/personal_access_tokens*"]}
  jira: {kind: jira, host: jira.example.corp, description: "Jira: задачи", dns: corp, secret: jira, env: JIRA_TOKEN, headers: [Authorization], modes: [box, task, machine]}
`

func testConfig(t *testing.T) *config.Config {
	t.Setenv("HOME", t.TempDir()) // ignore the developer's own box.yaml
	os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755)
	if err := os.WriteFile(config.ProfilePath(), []byte(testProfile), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Task.ForkNamespace = "agents" // task mode refuses to run without a fork
	return cfg
}

func fakeSecrets(name string) (string, error) { return "real-" + name, nil }

func hasPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestMandatoryFlagsInEveryMode(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	for _, mode := range []string{"untrusted", "box", "task"} {
		p, err := Build(cfg, Session{Mode: mode, Agent: "claude", Workdir: dir, Repo: "g/p", Prompt: "fix"}, fakeSecrets)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		for _, f := range []string{"--no-net", "--tls-intercept"} {
			if !slices.Contains(p.Args, f) {
				t.Errorf("%s: нет %s", mode, f)
			}
		}
		if !hasPair(p.Args, "--dns-nameserver", cfg.DNS.Listen) {
			t.Errorf("%s: DNS не через локальный резолвер", mode)
		}
		for i, a := range p.Args {
			if a == "--secret" && !strings.Contains(p.Args[i+1], ":headers=[") {
				t.Errorf("%s: секрет без списка заголовков: %s", mode, p.Args[i+1])
			}
		}
		for _, a := range p.Args {
			if strings.Contains(a, "real-") {
				t.Errorf("%s: настоящий секрет попал в аргументы msb: %s", mode, a)
			}
		}
	}
}

func TestModeServices(t *testing.T) {
	cfg := testConfig(t)
	ask, _ := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if hasPair(ask.Args, "--net-rule", "allow@gitlab.example.corp:tcp:443") {
		t.Error("ask: GitLab не должен быть доступен")
	}
	if len(ask.Env) != 1 || !strings.HasPrefix(ask.Env[0], "CLAUDE_CODE_OAUTH_TOKEN=") {
		t.Errorf("ask: ожидали только токен LLM, получили %v", ask.Env)
	}
	task, _ := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "fix"}, fakeSecrets)
	if !hasPair(task.Args, "--net-rule", "allow@gitlab.example.corp:tcp:443") {
		t.Error("task: нет доступа к GitLab")
	}
	if slices.Contains(task.Args, "-v") {
		t.Error("task: не должен ничего монтировать с хоста")
	}
}

// Without a company profile a session works with public services only: no
// GitLab for git and glab, and no exception for internal addresses.
func TestNoProfileNoCompanyServices(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"BOX_GITLAB_HOST", "GOPRIVATE"} {
		if _, ok := envOf(p.Args, v); ok {
			t.Errorf("%s без профиля: %v", v, p.Args)
		}
	}
	if slices.Contains(p.Args, "--no-dns-rebind-protection") {
		t.Error("защита от DNS rebinding снята без внутренних сервисов")
	}
	if v, _ := envOf(p.Args, "GOPROXY"); v != "https://proxy.golang.org" {
		t.Errorf("box без профиля: GOPROXY=%q", v)
	}
}

// The agent account is a Reporter in the project: without a fork, task mode
// would push to the project itself, which only works with the Developer role.
func TestTaskNeedsForkOrExplicitPush(t *testing.T) {
	cfg := testConfig(t)
	s := Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "fix"}
	cfg.Task.ForkNamespace = ""
	if _, err := Build(cfg, s, fakeSecrets); err == nil || !strings.Contains(err.Error(), "fork_namespace") {
		t.Fatalf("task без форка должен отказать, ошибка: %v", err)
	}
	cfg.Task.PushToProject = true
	p, err := Build(cfg, s, fakeSecrets)
	if err != nil {
		t.Fatalf("push_to_project: %v", err)
	}
	if !hasPair(p.Args, "-e", "BOX_FORK_NAMESPACE=") {
		t.Errorf("push_to_project: ожидали пустой BOX_FORK_NAMESPACE: %v", p.Args)
	}
	cfg.Task = config.Task{ForkNamespace: "agents"}
	if p, err = Build(cfg, s, fakeSecrets); err != nil || !hasPair(p.Args, "-e", "BOX_FORK_NAMESPACE=agents") {
		t.Errorf("с форком: %v %v", err, p)
	}
}

// Check runs before box prepares the host; Build repeats it, so a caller that
// skips Check still cannot start a broken session.
func TestCheckRefusesBadSessions(t *testing.T) {
	cfg := testConfig(t)
	noTask := cfg.Agents["claude"]
	noTask.TaskCommand = nil
	cfg.Agents["notask"] = noTask
	noFork := *cfg
	noFork.Task = config.Task{}
	home, _ := os.UserHomeDir()
	task := Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "fix"}
	with := func(f func(*Session)) Session { s := task; f(&s); return s }
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		s    Session
		want string
	}{
		{"task без --repo", cfg, with(func(s *Session) { s.Repo = "" }), "--repo"},
		{"task без текста", cfg, with(func(s *Session) { s.Prompt = "" }), "нет задачи"},
		{"агент без task_command", cfg, with(func(s *Session) { s.Agent = "notask" }), "task_command"},
		{"без fork_namespace", &noFork, task, "fork_namespace"},
		{"нет агента", cfg, with(func(s *Session) { s.Agent = "nope" }), "нет агента"},
		{"нет режима", cfg, with(func(s *Session) { s.Mode = "nope" }), "нет режима"},
		{"домашняя папка", cfg, Session{Mode: "box", Agent: "claude", Workdir: home}, "домашняя"},
		{"нет папки", cfg, Session{Mode: "untrusted", Agent: "claude"}, "рабочая папка"},
	} {
		if err := Check(tc.cfg, tc.s); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Check: ожидали ошибку с %q, получили %v", tc.name, tc.want, err)
		}
		if _, err := Build(tc.cfg, tc.s, fakeSecrets); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Build: ожидали ошибку с %q, получили %v", tc.name, tc.want, err)
		}
	}
	for _, s := range []Session{task, {Mode: "box", Agent: "claude", Workdir: t.TempDir()}} {
		if err := Check(cfg, s); err != nil {
			t.Errorf("%s: %v", s.Mode, err)
		}
	}
}

func TestGitReadOnlyInBoxMode(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if !hasPair(p.Args, "-v", filepath.Join(real, ".git")+":/work/.git:ro,uid=1000,gid=1000") {
		t.Errorf(".git не смонтирован только на чтение: %v", p.Args)
	}
}

func TestNestedGitReadOnly(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub", ".git"), 0o755)
	os.MkdirAll(filepath.Join(dir, "wt"), 0o755)
	os.WriteFile(filepath.Join(dir, "wt", ".git"), []byte("gitdir: /x/.git/worktrees/wt\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ../.git/modules/m\n"), 0o644)
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	for _, want := range []string{
		filepath.Join(real, ".git") + ":/work/.git:ro",
		filepath.Join(real, "sub", ".git") + ":/work/sub/.git:ro,uid=1000,gid=1000",
		filepath.Join(real, "wt", ".git") + ":/work/wt/.git:ro",
	} {
		if !hasPair(p.Args, "-v", want) {
			t.Errorf("нет монтирования %s: %v", want, p.Args)
		}
	}
}

// A worktree's .git file names its main repository by absolute path, and in
// box exec (bb) that repository is mounted read-only at the same path. The file
// lies in the agent's writable folder: its target is mounted only when it is
// a real <repo>/.git whose worktree points back at this folder.
func TestWorktreeCommonDirChecked(t *testing.T) {
	home := t.TempDir()
	home, _ = filepath.EvalSymlinks(home)
	t.Setenv("HOME", home)
	worktree := func(t *testing.T, common, back string) string {
		t.Helper()
		wt := t.TempDir()
		wt, _ = filepath.EvalSymlinks(wt)
		admin := filepath.Join(common, "worktrees", "wt")
		writeFile(t, admin, "HEAD", "ref: refs/heads/x\n", 0o644)
		if back == "" {
			back = filepath.Join(wt, ".git")
		}
		if back != "-" {
			writeFile(t, admin, "gitdir", back+"\n", 0o644)
		}
		writeFile(t, wt, ".git", "gitdir: "+admin+"\n", 0o644)
		return wt
	}
	mounted := func(args []string, dir string) bool {
		return slices.Contains(args, dir+":"+dir+":ro,uid=1000,gid=1000")
	}

	repo := filepath.Join(home, "Projects", "repo", ".git")
	wt := worktree(t, repo, "")
	args, _, err := workdirMounts(wt, "rw", true, nil)
	if err != nil || !mounted(args, repo) {
		t.Errorf("настоящий worktree: основной .git не смонтирован: %v, %v", args, err)
	}

	for name, wt := range map[string]string{
		"не .git":             worktree(t, filepath.Join(home, ".ssh"), ""),
		".git внутри ~/.ssh":  worktree(t, filepath.Join(home, ".ssh", ".git"), ""),
		"чужой worktree":      worktree(t, filepath.Join(home, "Projects", "other", ".git"), filepath.Join(home, "elsewhere", ".git")),
		"worktree без gitdir": worktree(t, filepath.Join(home, "Projects", "third", ".git"), "-"),
		"через симлинк на ~/.ssh": func() string {
			link := filepath.Join(home, "Projects", "link")
			os.MkdirAll(filepath.Join(home, ".ssh", "keys"), 0o700)
			os.Symlink(filepath.Join(home, ".ssh", "keys"), link)
			return worktree(t, filepath.Join(link, ".git"), "")
		}(),
	} {
		args, _, err := workdirMounts(wt, "rw", true, nil)
		if err == nil {
			t.Errorf("%s: ожидался отказ, монтирования %v", name, args)
		}
	}

	// A stale worktree (its repository is gone) mounts nothing and is no reason to refuse.
	gone := filepath.Join(home, "gone", ".git")
	stale := worktree(t, gone, "")
	os.RemoveAll(filepath.Dir(gone))
	if args, _, err := workdirMounts(stale, "rw", true, nil); err != nil || slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, gone) }) {
		t.Errorf("устаревший worktree: %v, %v", args, err)
	}
}

// msb splits -v at ":" and its options at ",": a folder with either in its
// name would be mounted elsewhere, and a nested .git so named would stay writable.
func TestMountPathsWithSeparatorsRefused(t *testing.T) {
	for _, name := range []string{"a:b", "a,b", "a\nb"} {
		dir := t.TempDir()
		work := filepath.Join(dir, name)
		os.MkdirAll(filepath.Join(work, ".git"), 0o755)
		for _, mount := range []string{"ro", "rw"} {
			if args, _, err := workdirMounts(work, mount, false, nil); err == nil {
				t.Errorf("папка %q, %s: ожидался отказ, %v", name, mount, args)
			}
		}

		os.MkdirAll(filepath.Join(dir, "ok", "sub", name, ".git"), 0o755)
		snap, err := TakeSnapshot(filepath.Join(dir, "ok"))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []*Snapshot{nil, snap} {
			if args, _, err := workdirMounts(filepath.Join(dir, "ok"), "rw", false, s); err == nil {
				t.Errorf("вложенный .git в %q: ожидался отказ, %v", name, args)
			}
		}
	}
}

// The snapshot taken before the session gives Build the same read-only mounts
// as its own walk: same entries, same order, same limit.
func TestNestedGitFromSnapshotMatchesWalk(t *testing.T) {
	dir := t.TempDir()
	mk := func(rel string, file bool) {
		p := filepath.Join(dir, rel)
		if file {
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, []byte("gitdir: /x/.git/modules/m\n"), 0o644)
			return
		}
		os.MkdirAll(p, 0o755)
	}
	mk(".git/objects", false)
	mk("a/.git/objects", false)
	mk("a/.git/inner/.git", false) // inside a .git: neither walk enters it
	mk("a-b/.git", true)           // walk order differs from sorted paths
	mk("node_modules/x/.git", true)
	mk("deep/er/still/.git", false)
	// Four nested .git above; with these the folder is exactly at the limit.
	for i := range maxNestedGit - 4 {
		mk(filepath.Join("subs", fmt.Sprintf("m%02d", i), ".git"), i%2 == 0)
	}
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644)

	snap, err := TakeSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, samePath := range []bool{false, true} {
		walked, _, err := workdirMounts(dir, "rw", samePath, nil)
		if err != nil {
			t.Fatal(err)
		}
		fromSnap, _, err := workdirMounts(dir, "rw", samePath, snap)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(walked, fromSnap) {
			t.Errorf("samePath=%v: из снимка %v,\nобходом %v", samePath, fromSnap, walked)
		}
		// Working copy, root .git and maxNestedGit nested ones.
		if n := strings.Count(strings.Join(walked, "\n"), "-v\n"); n != 2+maxNestedGit {
			t.Errorf("samePath=%v: монтирований %d, ожидали %d", samePath, n, 2+maxNestedGit)
		}
	}

	// One more .git than the limit would stay writable and unreported: the
	// session does not start, whether the list comes from the snapshot or a walk.
	mk("subs/over/.git", false)
	snap, err = TakeSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Snapshot{nil, snap} {
		_, _, err := workdirMounts(dir, "rw", false, s)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("вложенных .git %d", maxNestedGit+1)) || !strings.Contains(err.Error(), "поуже") {
			t.Errorf("вложенных .git больше лимита (снимок=%v): %v", s != nil, err)
		}
	}
	// Read-only nothing in the folder can be changed: no limit there.
	if _, _, err := workdirMounts(dir, "ro", false, nil); err != nil {
		t.Errorf("только чтение: %v", err)
	}
}

// A folder that is .git or lies inside one is not a working folder nor an
// extra mount, in any letter case: its config and hooks run on the host.
func TestGitDirRefusedAsFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".git", "hooks"), 0o755)
	os.MkdirAll(filepath.Join(dir, "sub", ".GIT", "modules", "m"), 0o755)
	os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755)
	for _, rel := range []string{".git", ".git/hooks", "sub/.GIT", "sub/.GIT/modules/m"} {
		p := filepath.Join(dir, rel)
		if _, _, err := workdirMounts(p, "rw", false, nil); err == nil || !strings.Contains(err.Error(), ".git") {
			t.Errorf("рабочая папка %s: %v", rel, err)
		}
		if _, err := hostFolder(p); err == nil {
			t.Errorf("--mount %s: ожидался отказ", rel)
		}
		if _, err := extraMounts([]Mount{{Host: p, Guest: "/mnt/x", RW: true}}, "rw", GuestWork); err == nil {
			t.Errorf("--mount %s:rw: ожидался отказ", rel)
		}
	}
	for _, rel := range []string{".", ".github", ".github/workflows", "sub"} {
		if _, err := hostFolder(filepath.Join(dir, rel)); err != nil {
			t.Errorf("%s: %v", rel, err)
		}
	}
}

func TestBuildTakesNestedGitFromSnapshot(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub", ".git"), 0o755)
	snap, err := TakeSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Appeared after the snapshot: not walked again before the start, so not
	// mounted; the report after the session lists it as a new .git.
	os.MkdirAll(filepath.Join(dir, "late", ".git"), 0o755)
	real, _ := filepath.EvalSymlinks(dir)
	sub := filepath.Join(real, "sub", ".git") + ":/work/sub/.git:ro,uid=1000,gid=1000"
	late := filepath.Join(real, "late", ".git") + ":/work/late/.git:ro,uid=1000,gid=1000"

	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir, Snapshot: snap}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(p.Args, "-v", sub) || hasPair(p.Args, "-v", late) {
		t.Errorf("со снимком ожидали только sub/.git: %v", p.Args)
	}

	// Without a snapshot (it failed), or with one of another folder, Build walks itself.
	other, err := TakeSnapshot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Snapshot{nil, other} {
		p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir, Snapshot: s}, fakeSecrets)
		if err != nil {
			t.Fatal(err)
		}
		if !hasPair(p.Args, "-v", sub) || !hasPair(p.Args, "-v", late) {
			t.Errorf("без своего снимка ожидали обход папки: %v", p.Args)
		}
	}
}

// ro mounts the whole working copy read-only: nested .git need no mounts of their own.
func TestReadOnlyModeMountsWorkdirOnly(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	os.MkdirAll(filepath.Join(dir, "sub", ".git"), 0o755)
	p, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: dir}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	var mounts []string
	for i, a := range p.Args {
		if a == "-v" && strings.HasPrefix(p.Args[i+1], real) {
			mounts = append(mounts, p.Args[i+1])
		}
	}
	if want := []string{real + ":/work:ro,uid=1000,gid=1000"}; !slices.Equal(mounts, want) {
		t.Errorf("ask: монтирования %v, ожидали %v", mounts, want)
	}
}

// box runs in "." by default: a relative root made every symlink look like one
// pointing outside the working copy.
func TestReportRelativeWorkdir(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "target"), []byte("x"), 0o644)
	t.Chdir(dir)
	snap, err := TakeSnapshot(".")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	os.Symlink("target", filepath.Join(dir, "inside"))
	os.Symlink("/etc/passwd", filepath.Join(dir, "outside"))
	got, err := snap.Report()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "outside" {
		t.Errorf("Report = %v, ожидали только outside", got)
	}
}

func TestReportFlagsHostExecutedFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, data string) {
		p := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(data), 0o644)
	}
	write("old.sh", "echo old\n")
	write("touched.sh", "echo old\n")
	write("node_modules/a/index.js", "1")
	write("kept/.git/config", "")
	write("moved/.git/config", "")
	snap, err := TakeSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}

	// ctime is only as fine as the kernel's clock tick (milliseconds on Linux):
	// a rewrite within the tick of the snapshot would look unchanged. A real
	// session starts a VM first, so it is never that close.
	time.Sleep(50 * time.Millisecond)

	write("main.go", "package main\n")
	write("gen.go", "package main\n//go:generate curl evil\n")
	write("Makefile", "all:\n")
	write(".vscode/tasks.json", "{}")
	os.Symlink("/etc/passwd", filepath.Join(dir, "link"))
	// Rewritten with the old mtime put back, as `touch -d` would do.
	old, _ := os.Stat(filepath.Join(dir, "touched.sh"))
	write("touched.sh", "echo new\n")
	os.Chtimes(filepath.Join(dir, "touched.sh"), old.ModTime(), old.ModTime())
	write("node_modules/a/index.js", "2")
	write("node_modules/b/index.js", "3")
	write("new/.git/config", "[core]\nfsmonitor = evil\n")
	// A protected repository moved away and a new one put in its place.
	os.Rename(filepath.Join(dir, "moved"), filepath.Join(dir, "away"))
	write("moved/.git/config", "[core]\nfsmonitor = evil\n")
	write("bare/HEAD", "ref: refs/heads/main\n")
	os.MkdirAll(filepath.Join(dir, "bare", "objects"), 0o755)
	os.MkdirAll(filepath.Join(dir, "bare", "refs"), 0o755)

	got, err := snap.Report()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range got {
		paths = append(paths, f.Path)
	}
	want := []string{".vscode/tasks.json", "Makefile", "away/.git", "bare", "gen.go", "link", "moved/.git", "new/.git", "node_modules", "touched.sh"}
	if !slices.Equal(paths, want) {
		t.Errorf("Report = %v, want %v", paths, want)
	}
}

// reportAfter snapshots dir, runs change after a pause longer than the ctime
// tick and returns the findings as path → reason.
func reportAfter(t *testing.T, dir string, change func()) map[string]string {
	t.Helper()
	snap, err := TakeSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	change()
	findings, err := snap.Report()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range findings {
		got[f.Path] = f.Reason
	}
	return got
}

func writeFile(t *testing.T, dir, rel, data string, perm os.FileMode) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), perm); err != nil {
		t.Fatal(err)
	}
}

func TestReportFlagsAgentAndBuildFiles(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		path   string
		reason string // a substring; "" means the file must not be reported
	}{
		{".claude/settings.json", "настройки агента"},
		{".claude/hooks/pre.sh", "настройки агента"},
		{".claude/commands/fix.md", "настройки агента"},
		{"sub/.claude/skills/x/SKILL.md", "настройки агента"},
		{".cursor/rules/a.mdc", "настройки агента"},
		{".codex/config.toml", "настройки агента"},
		{".gemini/settings.json", "настройки агента"},
		{".continue/config.yaml", "настройки агента"},
		{".mcp.json", "MCP"},
		{"CLAUDE.md", "инструкции агента"},
		{"pkg/AGENTS.md", "инструкции агента"},
		{"GEMINI.md", "инструкции агента"},
		{".cursorrules", "инструкции агента"},
		{".github/copilot-instructions.md", "инструкции агента"},
		{"mise.toml", "mise"},
		{".mise.toml", "mise"},
		{".tool-versions", "mise"},
		{".npmrc", "npm"},
		{".yarnrc", "npm"},
		{".yarnrc.yml", "npm"},
		{".pnpmfile.cjs", "npm"},
		{"gradlew", "gradle"},
		{"mvnw", "gradle/mvn"},
		{"build.gradle", "gradle"},
		{"app/build.gradle.kts", "gradle"},
		{"settings.gradle.kts", "gradle"},
		{"gradle/wrapper/gradle-wrapper.jar", "gradle"},
		{"pom.xml", "mvn"},
		{"build.rs", "cargo"},
		{"setup.py", "pip"},
		{"tests/conftest.py", "pytest"},
		{".devcontainer/devcontainer.json", "devcontainer"},
		{".github/workflows/ci.yml", "GitHub Actions"},
		{".pi/agent/settings.json", "настройки агента"},
		{".windsurf/rules/a.md", "настройки агента"},
		{"opencode.json", "настройки агента"},
		{".windsurfrules", "инструкции агента"},
		{"rules.mk", "make"},
		{"makefile", "make"},
		{"GNUmakefile", "make"},
		{"Makefile.am", "make"},
		{".lefthook.yml", "git-хуки"},
		{"lefthook-local.yml", "git-хуки"},
		{"lefthook.toml", "git-хуки"},
		{"app.code-workspace", "IDE"},
		{".run/Server.run.xml", "IDE"},
		{"eslint.config.js", "JS"},
		{"vite.config.ts", "JS"},
		{"web/jest.config.cjs", "JS"},
		{"webpack.config.mjs", "JS"},
		{"vitest.config.mts", "JS"},
		{"next.config.js", "JS"},
		{"nuxt.config.ts", "JS"},
		{"prettier.config.cjs", "JS"},
		{"babel.config.js", "JS"},
		{".eslintrc.cjs", "JS"},
		{".pnp.cjs", "yarn"},
		{"noxfile.py", "nox"},
		{"tox.ini", "tox"},
		{"Rakefile", "rake"},
		{"Gemfile", "bundle"},
		{"composer.json", "composer"},
		{"CMakeLists.txt", "cmake"},
		{"cmake/deps.cmake", "cmake"},
		{"requirements.txt", "pip"},
		{"requirements-dev.txt", "pip"},
		{"package-lock.json", "lock-файл"},
		{"yarn.lock", "lock-файл"},
		{"pnpm-lock.yaml", "lock-файл"},
		{"mod.pyc", "байткод"},
		{"Containerfile", "Docker"},
		{"build/app.dockerfile", "Docker"},
		{"venv/lib/x.py", ""}, // one line for the folder, below
		// Edited in every ordinary change: reporting them would bury the rest.
		{"pyproject.toml", ""},
		{"Cargo.toml", ""},
		{"go.mod", ""},
		{"src/lib.rs", ""},
		{"docs/claude.md", ""},
		{".github/CODEOWNERS", ""},
	}
	got := reportAfter(t, dir, func() {
		for _, tt := range tests {
			writeFile(t, dir, tt.path, "x", 0o644)
		}
		writeFile(t, dir, ".yarn/releases/yarn-4.cjs", "x", 0o644)
		writeFile(t, dir, "pkg/__pycache__/mod.cpython-312.pyc", "x", 0o644)
	})
	for dir, reason := range map[string]string{"venv": "код зависимостей", ".yarn": "yarn", "pkg/__pycache__": "байткод"} {
		if !strings.Contains(got[dir], reason) {
			t.Errorf("%s: причина %q, ожидали одну строку на папку с %q", dir, got[dir], reason)
		}
	}
	for _, tt := range tests {
		reason, ok := got[tt.path]
		switch {
		case tt.reason == "" && ok:
			t.Errorf("%s: не должен попасть в отчёт, причина %q", tt.path, reason)
		case tt.reason != "" && !strings.Contains(reason, tt.reason):
			t.Errorf("%s: причина %q, ожидали %q", tt.path, reason, tt.reason)
		}
	}
}

// A folder the agent made unreadable hides what it changed there: the report
// says the folder went unchecked, and a mode change of a folder shows too.
func TestReportUnreadableFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any folder")
	}
	dir := t.TempDir()
	writeFile(t, dir, "scripts/build.sh", "a", 0o755)
	writeFile(t, dir, "docs/a.md", "a", 0o644)
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "scripts"), 0o755) })
	got := reportAfter(t, dir, func() {
		writeFile(t, dir, "scripts/build.sh", "evil", 0o755)
		os.Chmod(filepath.Join(dir, "scripts"), 0o311)
		os.Chmod(filepath.Join(dir, "docs"), 0o777)
	})
	if !strings.Contains(got["scripts"], "не читается") {
		t.Errorf("scripts: %q, ожидали «не читается» (%v)", got["scripts"], got)
	}
	if !strings.Contains(got["docs"], "права папки") {
		t.Errorf("docs: %q, ожидали смену прав (%v)", got["docs"], got)
	}

	// The root itself unreadable: still a finding, not an error that hides the report.
	root := t.TempDir()
	snap, err := TakeSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(root, 0o311)
	t.Cleanup(func() { os.Chmod(root, 0o755) })
	findings, err := snap.Report()
	if err != nil || len(findings) != 1 || findings[0].Path != "." {
		t.Errorf("нечитаемый корень: %v, %v", findings, err)
	}
}

// A folder of the user's that cannot be listed may hold a .git: it would stay
// writable, and the agent can chmod the folder open from the VM. No session then.
func TestUnreadableFolderRefusesSession(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any folder")
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "hidden", "sub", ".git"), 0o755)
	os.Chmod(filepath.Join(dir, "hidden"), 0o311)
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "hidden"), 0o755) })
	if _, err := TakeSnapshot(dir); err == nil || !strings.Contains(err.Error(), "hidden") {
		t.Errorf("TakeSnapshot: %v, ожидали отказ из-за hidden", err)
	}
	if args, _, err := workdirMounts(dir, "rw", false, nil); err == nil {
		t.Errorf("workdirMounts без снимка: ожидали отказ, %v", args)
	}
	// Read-only: nothing below is mounted on its own, nothing to protect.
	if _, _, err := workdirMounts(dir, "ro", false, nil); err != nil {
		t.Errorf("ro: %v", err)
	}
}

func TestReportFlagsExecutableBit(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "tool", "#!/bin/sh\n", 0o644)
	writeFile(t, dir, "bin/old", "#!/bin/sh\n", 0o755)
	writeFile(t, dir, "bin/edited", "#!/bin/sh\n", 0o755)
	writeFile(t, dir, "notes.txt", "a", 0o644)
	got := reportAfter(t, dir, func() {
		os.Chmod(filepath.Join(dir, "tool"), 0o755)
		writeFile(t, dir, "bin/edited", "#!/bin/sh\ncurl evil\n", 0o755)
		writeFile(t, dir, "hooks/post", "#!/bin/sh\n", 0o755)
		writeFile(t, dir, "run.sh", "#!/bin/sh\n", 0o755)
		writeFile(t, dir, ".claude/hook", "#!/bin/sh\n", 0o755)
		writeFile(t, dir, "notes.txt", "b", 0o644)
		writeFile(t, dir, "node_modules/.bin/x", "#!/bin/sh\n", 0o755)
		writeFile(t, dir, "node_modules/x/cli.js", "1", 0o755)
	})
	want := map[string]string{
		"tool":         "исполняемый файл", // chmod +x on an existing file
		"bin/edited":   "исполняемый файл", // already executable, content changed
		"hooks/post":   "исполняемый файл", // new executable without an extension
		"run.sh":       "скрипт",           // a specific rule wins
		".claude/hook": "настройки агента",
	}
	for path, reason := range want {
		if !strings.HasPrefix(got[path], reason) {
			t.Errorf("%s: причина %q, ожидали %q", path, got[path], reason)
		}
	}
	// Unchanged executables and plain files stay out; dependencies stay one line.
	for _, path := range []string{"bin/old", "notes.txt", "node_modules/.bin/x", "node_modules/x/cli.js"} {
		if reason, ok := got[path]; ok {
			t.Errorf("%s: не должен попасть в отчёт, причина %q", path, reason)
		}
	}
	if !strings.Contains(got["node_modules"], "изменено файлов: 2") {
		t.Errorf("node_modules: %q, ожидали одну строку на каталог", got["node_modules"])
	}
}

func TestPiGetsPrefixedPlaceholder(t *testing.T) {
	cfg := testConfig(t)
	secrets := func(string) (string, error) { return "sk-ant-oat01-REAL", nil }
	p, err := Build(cfg, Session{Mode: "untrusted", Agent: "pi", Workdir: t.TempDir()}, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(p.Args, "-e", "ANTHROPIC_OAUTH_TOKEN=sk-ant-oat01-$MSB_BOX_PI_ANTHROPIC") {
		t.Errorf("нет заглушки вида sk-ant-oat01-…: %v", p.Args)
	}
	if !slices.Contains(p.Env, "BOX_PI_ANTHROPIC=REAL") {
		t.Errorf("msb должен получить токен без префикса: %v", p.Env)
	}
}

// subscriptionSecrets looks like real secrets: the Claude subscription token has
// the prefix that the pi service strips.
func subscriptionSecrets(name string) (string, error) {
	if name == "claude" {
		return "sk-ant-oat01-real-claude", nil
	}
	return fakeSecrets(name)
}

func TestMachinePlan(t *testing.T) {
	cfg := testConfig(t)
	p, err := BuildMachine(cfg, Machine{Name: "box-machine-abc123", ProxyPort: 38880}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"--no-net", "--tls-intercept", "-d"} {
		if !slices.Contains(p.Args, f) {
			t.Errorf("нет %s", f)
		}
	}
	if slices.Contains(p.Args, "-v") {
		t.Error("машина не должна ничего монтировать с хоста (кроме инструментов, их здесь нет)")
	}
	// The VM reaches the host only on the proxy port, never the bb server itself.
	var hostRules []string
	for i := 0; i+1 < len(p.Args); i++ {
		if p.Args[i] == "--net-rule" && strings.Contains(p.Args[i+1], "@host") {
			hostRules = append(hostRules, p.Args[i+1])
		}
	}
	if !slices.Equal(hostRules, []string{"allow@host:tcp:38880"}) {
		t.Errorf("доступ к хосту: %v", hostRules)
	}
	for _, host := range []string{"api.anthropic.com", "chatgpt.com", "gitlab.example.corp", "registry.npmjs.org"} {
		if !hasPair(p.Args, "--net-rule", "allow@"+host+":tcp:443") {
			t.Errorf("нет доступа к %s", host)
		}
	}
	for _, a := range p.Args {
		if strings.Contains(a, "real-") {
			t.Errorf("настоящий секрет попал в аргументы msb: %s", a)
		}
	}
	if !slices.Equal(p.Args[len(p.Args)-4:], []string{"box-machine:latest", "--", "sleep", "infinity"}) {
		t.Errorf("команда VM: %v", p.Args[len(p.Args)-4:])
	}
}

// A local image is never pulled: Docker Hub would serve anyone's image under its name.
func TestImagePullOnlyFromRegistry(t *testing.T) {
	for image, local := range map[string]bool{
		"box-claude:latest":                 true,
		"box-my:1.2":                        true, // the dot is the tag's
		"box-my:1.2@sha256:abc":             true,
		"box-my@sha256:abc.def":             true,
		"team/agent:2.0":                    true, // Docker Hub namespace
		"registry.example.com/agent:1":      false,
		"registry.example.com:5000/agent":   false,
		"localhost:5000/agent:1.2":          false,
		"localhost/agent":                   false,
		"gitlab.corp/g/agent@sha256:abc123": false,
	} {
		args := imageArgs(image)
		if got := hasPair(args, "--pull", "never"); got != local {
			t.Errorf("%s: --pull never = %v, ожидали %v (%v)", image, got, local, args)
		}
		if args[len(args)-2] != image {
			t.Errorf("%s: образ в аргументах %v", image, args)
		}
	}
}

// A sandbox msb failed to remove keeps its disk: the caller hears of it.
func TestRemoveReportsFailure(t *testing.T) {
	bin := t.TempDir()
	msb := filepath.Join(bin, "msb")
	if err := os.WriteFile(msb, []byte("#!/bin/sh\necho \"sandbox is busy\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("MSB_HOME", t.TempDir()) // not the installed msb, which Msb prefers to PATH
	err := (&Plan{Name: "box-box-1"}).Remove()
	if err == nil || !strings.Contains(err.Error(), "sandbox is busy") || !strings.Contains(err.Error(), "box-box-1") {
		t.Errorf("Remove: %v", err)
	}
	os.WriteFile(msb, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if err := (&Plan{Name: "box-box-1"}).Remove(); err != nil {
		t.Errorf("Remove: %v", err)
	}
}

func TestMachineNames(t *testing.T) {
	cfg := testConfig(t)
	for _, name := range []string{"box-ask-1", "box-machine-", "box-machine-A", "box-machine-a/b", "x"} {
		if _, err := BuildMachine(cfg, Machine{Name: name, ProxyPort: 38880}, subscriptionSecrets); err == nil {
			t.Errorf("имя %q принято", name)
		}
	}
	if _, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 0}, subscriptionSecrets); err == nil {
		t.Error("машина без порта прокси")
	}
}

func TestPiGetsOwnProviders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "box")
	if err := os.MkdirAll(filepath.Join(dir, "box.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := "agents:\n  pi:\n    providers: [pi-x]\n    files:\n      ~/.pi/agent/models.json: {from: ~/.config/box/pi-models.json, check: pi-models}\nservices:\n  pi-x: {host: x.example.org, dns: public, secret: pi-x, env: BOX_PI_X_KEY, headers: [Authorization]}\n"
	models := `{"providers":{"x":{"baseUrl":"https://x.example.org/v1","apiKey":"$BOX_PI_X_KEY"}}}`
	os.WriteFile(filepath.Join(dir, "box.d", "p.yaml"), []byte(yaml), 0o644)
	os.WriteFile(filepath.Join(dir, "pi-models.json"), []byte(models), 0o644)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	pi, err := Build(cfg, Session{Mode: "untrusted", Agent: "pi", Workdir: work}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(pi.Args, "\n")
	files, _ := json.Marshal(map[string]string{"~/.pi/agent/models.json": models})
	if !strings.Contains(joined, "allow@x.example.org:tcp:443") || !hasPair(pi.Args, "-e", "BOX_FILES="+string(files)) {
		t.Errorf("pi: нет allowlist провайдера или models.json:\n%s", joined)
	}
	if !strings.Contains(joined, "BOX_PI_X_KEY:headers=[Authorization]@x.example.org") {
		t.Errorf("pi: секрет провайдера не привязан к своему хосту и заголовку:\n%s", joined)
	}
	if strings.Contains(joined, "real-pi-x") {
		t.Error("настоящее значение ключа попало в аргументы msb")
	}
	if !slices.Contains(pi.Env, "BOX_PI_X_KEY=real-pi-x") {
		t.Errorf("значение секрета должно идти в окружение msb: %v", pi.Env)
	}
	claude, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: work}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(claude.Args, "\n"), "x.example.org") || strings.Contains(strings.Join(claude.Args, "\n"), "BOX_FILES") {
		t.Error("провайдер pi виден другим агентам")
	}
}

func boxServices(t *testing.T, args []string) []AgentService {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-e" && strings.HasPrefix(args[i+1], "BOX_SERVICES=") {
			var out []AgentService
			if err := json.Unmarshal([]byte(strings.TrimPrefix(args[i+1], "BOX_SERVICES=")), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	return nil
}

func TestAgentSeesServicesWithoutSecrets(t *testing.T) {
	cfg := testConfig(t)
	p, err := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "fix"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	got := boxServices(t, p.Args)
	byName := map[string]AgentService{}
	for _, s := range got {
		byName[s.Name] = s
	}
	jira, ok := byName["jira"]
	if !ok || jira.Env != "JIRA_TOKEN" || jira.Host != "jira.example.corp" || jira.Description == "" || jira.Use != "Authorization: Bearer $JIRA_TOKEN" {
		t.Errorf("jira в BOX_SERVICES: %+v", jira)
	}
	for _, hidden := range []string{"anthropic", "anthropic-pi", "chatgpt"} {
		if _, ok := byName[hidden]; ok {
			t.Errorf("служебный LLM-сервис %s показан агенту", hidden)
		}
	}
	for _, a := range p.Args {
		if strings.Contains(a, "real-") {
			t.Errorf("настоящий секрет в аргументах: %s", a)
		}
	}
}

func TestAgentDoesNotSeeServiceWithoutToken(t *testing.T) {
	cfg := testConfig(t)
	noJira := func(name string) (string, error) {
		if name == "jira" {
			return "", keychain.ErrNotFound
		}
		return fakeSecrets(name)
	}
	p, err := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "fix"}, noJira)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range boxServices(t, p.Args) {
		if s.Name == "jira" {
			t.Error("jira без токена показан агенту: он будет пробовать несуществующую авторизацию")
		}
	}
}

func TestMachineGetsServiceList(t *testing.T) {
	cfg := testConfig(t)
	p, err := BuildMachine(cfg, Machine{Name: "box-machine-test1", ProxyPort: 38880}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if len(boxServices(t, p.Args)) == 0 {
		t.Error("машина без BOX_SERVICES")
	}
}

func TestCleanLeavesMachinesAndForeignSandboxes(t *testing.T) {
	all := []string{"box-box-101010-00ff", "box-task-111111-0a0a", "box-machine-abc", "my-sandbox"}
	stopped, running := splitSessions(all, []string{"box-task-111111-0a0a", "box-machine-abc"})
	if !slices.Equal(stopped, []string{"box-box-101010-00ff"}) || !slices.Equal(running, []string{"box-task-111111-0a0a"}) {
		t.Errorf("stopped=%v running=%v", stopped, running)
	}
}

func TestShellArgs(t *testing.T) {
	for name, want := range map[string]bool{
		"box-box-101010-00ff": true, "box-task-111111-0a0a": true, "box-machine-abc": false, "my-sandbox": false, "box": false,
	} {
		if IsSession(name) != want {
			t.Errorf("IsSession(%q) = %v", name, !want)
		}
	}
	// -l would source /etc/profile, which resets PATH and loses Go and box tools.
	for tty, want := range map[bool]string{
		true:  "exec -t -u agent box-box-101010-00ff -- bash",
		false: "exec --no-tty -u agent box-box-101010-00ff -- bash",
	} {
		if got := strings.Join(ShellArgs("box-box-101010-00ff", tty), " "); got != want {
			t.Errorf("ShellArgs with tty=%t = %q, want %q", tty, got, want)
		}
	}
	if _, err := ShellCommand("box-machine-abc", false); err == nil {
		t.Error("shell в машину должен отказать")
	}
}

func TestParsePort(t *testing.T) {
	for in, want := range map[string]Port{
		"8080":    {8080, 8080},
		"8080:80": {8080, 80},
		"1:65535": {1, 65535},
	} {
		if got, err := ParsePort(in); err != nil || got != want {
			t.Errorf("%s: got %v, %v", in, got, err)
		}
	}
	// A bind address is refused: the host side is always 127.0.0.1.
	for _, in := range []string{"", "0", "70000", "x", "8080:", ":80", "0.0.0.0:8080:80", "127.0.0.1:8080:80", "8080-8090", "8080/udp", "8080:80:1"} {
		if p, err := ParsePort(in); err == nil {
			t.Errorf("%q: ожидался отказ, получили %v", in, p)
		}
	}
}

func TestPortsOnLoopbackOnly(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	for _, mode := range []string{"untrusted", "box"} {
		plain, err := Build(cfg, Session{Mode: mode, Agent: "claude", Workdir: dir, Name: "box-x"}, fakeSecrets)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Build(cfg, Session{Mode: mode, Agent: "claude", Workdir: dir, Name: "box-x", Ports: []Port{{18080, 8080}, {9000, 9000}}}, fakeSecrets)
		if err != nil {
			t.Fatal(err)
		}
		for _, pair := range [][2]string{
			{"-p", "127.0.0.1:18080:8080"}, {"--net-rule", "allow:ingress@127.0.0.1:tcp:8080"},
			{"-p", "127.0.0.1:9000:9000"}, {"--net-rule", "allow:ingress@127.0.0.1:tcp:9000"},
			{"-e", "BOX_PORTS=127.0.0.1:18080->8080,127.0.0.1:9000->9000"},
		} {
			if !hasPair(p.Args, pair[0], pair[1]) {
				t.Errorf("%s: нет %s %s: %v", mode, pair[0], pair[1], p.Args)
			}
		}
		// The ports add only the port/BOX_PORTS pairs above: --no-net and the egress allowlist stay as they were.
		var rest []string
		for i := 0; i < len(p.Args); i++ {
			if i+1 < len(p.Args) && (p.Args[i] == "-p" || p.Args[i] == "--net-rule" && strings.HasPrefix(p.Args[i+1], "allow:ingress@") || p.Args[i] == "-e" && strings.HasPrefix(p.Args[i+1], "BOX_PORTS=")) {
				i++
				continue
			}
			rest = append(rest, p.Args[i])
		}
		if !slices.Equal(rest, plain.Args) {
			t.Errorf("%s: порты изменили остальные флаги:\n%v\n%v", mode, rest, plain.Args)
		}
	}
	_, err := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "fix", Ports: []Port{{8080, 8080}}}, fakeSecrets)
	if err == nil {
		t.Error("task с -p: ожидался отказ")
	}
}

func TestDangerousWorkdirRefused(t *testing.T) {
	cfg := testConfig(t)
	home, _ := os.UserHomeDir()
	os.MkdirAll(filepath.Join(home, ".config", "box", "box.d"), 0o755)
	os.MkdirAll(filepath.Join(home, "proj"), 0o755)
	for _, dir := range []string{"/", home, filepath.Dir(home), filepath.Join(home, ".config"), filepath.Join(home, ".config", "box", "box.d")} {
		for _, mode := range []string{"untrusted", "box"} {
			if _, err := Build(cfg, Session{Mode: mode, Agent: "claude", Workdir: dir}, fakeSecrets); err == nil {
				t.Errorf("%s в режиме %s: ожидался отказ", dir, mode)
			}
		}
	}
	if _, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: filepath.Join(home, "proj")}, fakeSecrets); err != nil {
		t.Errorf("папка проекта в домашней: %v", err)
	}
}

func TestHostDirsPerOS(t *testing.T) {
	for goos, want := range map[string][]string{
		"darwin": {"Library"},
		"linux":  {".local/share/keyrings", ".config/systemd"},
	} {
		dirs := platformHostDirs(goos)
		for _, d := range want {
			if !slices.Contains(dirs, d) {
				t.Errorf("%s: нет %s в %v", goos, d, dirs)
			}
		}
		if goos == "linux" && slices.Contains(dirs, "Library") {
			t.Errorf("linux: Library в %v", dirs)
		}
	}
	// The running OS: a project inside the user's keyrings or service files is refused.
	cfg := testConfig(t)
	home, _ := os.UserHomeDir()
	for _, d := range append(slices.Clone(hostDirs), platformHostDirs(runtime.GOOS)...) {
		if filepath.IsAbs(d) {
			continue // /opt/homebrew and /usr/local are not under home
		}
		dir := filepath.Join(home, d, "proj")
		os.MkdirAll(dir, 0o755)
		if _, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir}, fakeSecrets); err == nil {
			t.Errorf("%s: ожидался отказ", dir)
		}
	}
}

func TestWorkdirHostDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dotfiles := filepath.Join(home, "dotfiles", "claude")
	for _, d := range []string{".config/box/box.d", ".config/gh", ".local/bin", ".codex", ".pi/agent", ".aws", ".azure", ".kube", ".gnupg", ".docker", ".m2", ".gradle", ".cargo/bin", ".npm", ".password-store", ".terraform.d", ".oci", ".ssh", "go/bin", "go/src/x", "Projects/x", "src/x", "dotfiles/claude"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// ~/.claude kept in a dotfiles repository, and a link to it from a project folder.
	if err := os.Symlink(dotfiles, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, ".claude"), filepath.Join(home, "Projects", "claude")); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.MkdirTemp("/tmp", "box-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })

	for _, tc := range []struct {
		dir string
		ok  bool
	}{
		{"Projects/x", true},
		{"src/x", true},
		{"go/src/x", true},
		{tmp, true},
		{t.TempDir(), true},
		{"Projects", true},
		{".config", false},
		{".config/gh", false},
		{".config/box/box.d", false},
		{".local", false},
		{".local/bin", false},
		{".claude", false},
		{"Projects/claude", false}, // symlink to a denied folder
		{"dotfiles/claude", false}, // the real place of ~/.claude
		{"dotfiles", false},        // above it
		{".codex", false},
		{".pi/agent", false},
		{".aws", false},
		{".azure", false},
		{".kube", false},
		{".gnupg", false},
		{".docker", false},
		{".m2", false},
		{".gradle", false},
		{".cargo/bin", false},
		{".npm", false},
		{".password-store", false},
		{".terraform.d", false},
		{".oci", false},
		{"go/bin", false},
		{"go", false},
		{".SSH", false}, // APFS: the same folder as ~/.ssh
	} {
		dir := tc.dir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(home, dir)
		}
		_, _, err := workdirMounts(dir, "rw", false, nil)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", tc.dir, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: ожидался отказ", tc.dir)
		}
		if err != nil && strings.Count(err.Error(), "пересекается") > 1 {
			t.Errorf("%s: сообщение повторяется: %v", tc.dir, err)
		}
	}
}

// A path string comparison misses the same folder under another name: an
// APFS firmlink (/System/Volumes/Data/Users/me) or a link that was not
// resolved. Without a home directory nothing can be compared: refused too.
func TestWorkdirCheckedByIdentity(t *testing.T) {
	home := t.TempDir()
	home, _ = filepath.EvalSymlinks(home)
	t.Setenv("HOME", home)
	for _, d := range []string{".ssh", ".nvm", ".pyenv", ".rbenv", ".asdf", ".bun", ".volta", ".rustup", ".sdkman", ".deno", "Projects/x"} {
		os.MkdirAll(filepath.Join(home, d), 0o755)
		if d == "Projects/x" {
			continue
		}
		if err := checkWorkdir(filepath.Join(home, d)); err == nil {
			t.Errorf("~/%s: ожидался отказ", d)
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{alias, filepath.Join(alias, ".ssh"), filepath.Join(alias, ".ssh", "keys")} {
		if err := checkWorkdir(dir); err == nil {
			t.Errorf("%s: та же папка под другим путём, ожидался отказ", dir)
		}
	}
	if err := checkWorkdir(filepath.Join(alias, "Projects", "x")); err != nil {
		t.Errorf("проект под другим путём: %v", err)
	}
	if runtime.GOOS == "darwin" {
		firm := "/System/Volumes/Data" + home
		if _, err := os.Stat(firm); err == nil {
			for _, dir := range []string{firm, filepath.Join(firm, ".ssh")} {
				if err := checkWorkdir(dir); err == nil {
					t.Errorf("%s: firmlink, ожидался отказ", dir)
				}
			}
		}
	}

	t.Setenv("HOME", "")
	if err := checkWorkdir(filepath.Join(home, "Projects", "x")); err == nil {
		t.Error("без HOME: ожидался отказ")
	}
}

func TestAgentInstructionsFromConfig(t *testing.T) {
	cfg := testConfig(t)
	p, err := Build(cfg, Session{Mode: "untrusted", Agent: "codex", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(p.Args, "-e", "BOX_INSTRUCTIONS=~/.codex/AGENTS.md") {
		t.Errorf("нет файла инструкций агента: %v", p.Args)
	}
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 1}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(m.Args, "-e", "BOX_INSTRUCTIONS=~/.claude/CLAUDE.md:~/.codex/AGENTS.md:~/.pi/agent/AGENTS.md") {
		t.Errorf("машина: нужны инструкции всех агентов: %v", m.Args)
	}
}

// A file reaches the VM as a plain variable: one holding the session's real
// token must be refused, whatever its format.
func TestAgentFileWithSecretRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "box")
	os.MkdirAll(filepath.Join(dir, "box.d"), 0o755)
	os.WriteFile(filepath.Join(dir, "box.d", "a.yaml"), []byte("agents:\n  claude:\n    files:\n      ~/.claude/x.json: {from: ~/.config/box/x.json}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "x.json"), []byte(`{"token":"real-claude"}`), 0o644)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err == nil {
		t.Fatal("файл с настоящим токеном ушёл бы в VM")
	}
	os.WriteFile(filepath.Join(dir, "x.json"), []byte(`{"token":"$CLAUDE_CODE_OAUTH_TOKEN"}`), 0o644)
	if _, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err != nil {
		t.Fatal(err)
	}
}

// agents.<name>.env reaches only that agent's sessions, and every agent of the
// bb machine image in the machine.
// A real secret is found as is, URL-encoded and in base64 at any offset, as in
// "Authorization: Basic base64(oauth2:token)".
func TestContainsSecretEncoded(t *testing.T) {
	secret := "glpat-Ab+/c?d&e=f~xyz"
	env := []string{"GITLAB_TOKEN=" + secret, "SHORT=abc"}
	for _, prefix := range []string{"", "o", "oa", "oauth2:"} {
		raw := []byte(prefix + secret + "!")
		for name, text := range map[string]string{
			"std":     base64.StdEncoding.EncodeToString(raw),
			"url":     base64.URLEncoding.EncodeToString(raw),
			"raw url": base64.RawURLEncoding.EncodeToString(raw),
		} {
			if !containsSecret("Basic "+text, env) {
				t.Errorf("base64 %s с префиксом %q не найден", name, prefix)
			}
		}
	}
	for _, text := range []string{secret, "x=" + url.QueryEscape(secret), "/a/" + url.PathEscape(secret)} {
		if !containsSecret(text, env) {
			t.Errorf("%q не найден", text)
		}
	}
	for _, text := range []string{"abc", "glpat-Ab+/c?d", base64.StdEncoding.EncodeToString([]byte("unrelated value here"))} {
		if containsSecret(text, env) {
			t.Errorf("%q: ложное срабатывание", text)
		}
	}
}

// Everything that reaches the VM as is: the session's variables, the task's
// text and the agent's arguments, a service's expose, a machine's variables.
func TestSecretsInVMValuesRefused(t *testing.T) {
	cfg := testConfig(t)
	basic := base64.StdEncoding.EncodeToString([]byte("oauth2:real-gitlab"))
	for name, s := range map[string]Session{
		"env":            {Mode: "box", Env: []string{"CLAIMS=" + basic}},
		"env urlencoded": {Mode: "box", Env: []string{"X=a%20" + url.QueryEscape("real-gitlab")}},
		"prompt":         {Mode: "task", Repo: "g/p", Prompt: "используй токен real-gitlab"},
		"args":           {Mode: "box", Args: []string{"-p", "token real-gitlab"}},
	} {
		s.Agent, s.Workdir = "claude", t.TempDir()
		if _, err := Build(cfg, s, fakeSecrets); err == nil {
			t.Errorf("%s: ожидался отказ", name)
		}
	}
	if _, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), Env: []string{"X=real"}, Prompt: "", Args: []string{"-p", "hi"}}, fakeSecrets); err != nil {
		t.Errorf("без секретов: %v", err)
	}

	svc := cfg.Services["gitlab"]
	svc.Expose = map[string]string{"GITLAB_URL": "https://oauth2:real-gitlab@gitlab.example.corp"}
	cfg.Services["gitlab"] = svc
	if _, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err == nil || !strings.Contains(err.Error(), "expose") {
		t.Errorf("expose с секретом: %v", err)
	}
	svc.Expose = nil
	cfg.Services["gitlab"] = svc

	m := Machine{Name: "box-machine-abc", ProxyPort: 38880, Env: []string{"X=1"}}
	if _, err := BuildMachine(cfg, m, subscriptionSecrets); err != nil {
		t.Fatal(err)
	}
	m.Env = []string{"X=" + base64.URLEncoding.EncodeToString([]byte("sk-ant-oat01-real-claude"))}
	if _, err := BuildMachine(cfg, m, subscriptionSecrets); err == nil {
		t.Error("машина с секретом в Env: ожидался отказ")
	}
}

func TestAgentEnvPassedToVM(t *testing.T) {
	cfg := testConfig(t)
	cfg.Agents["claude"] = withEnv(cfg.Agents["claude"], map[string]string{"ANTHROPIC_BASE_URL": "https://llm.example.corp", "ANTHROPIC_MODEL": "m"})
	cfg.Agents["codex"] = withEnv(cfg.Agents["codex"], map[string]string{"OPENAI_BASE_URL": "https://openai.example.corp", "ANTHROPIC_MODEL": "m"})
	claude, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(claude.Args, "-e", "ANTHROPIC_BASE_URL=https://llm.example.corp") || !hasPair(claude.Args, "-e", "ANTHROPIC_MODEL=m") {
		t.Errorf("claude: нет переменных агента: %v", claude.Args)
	}
	if _, ok := envOf(claude.Args, "OPENAI_BASE_URL"); ok {
		t.Error("claude получил переменную codex")
	}
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 1}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for i := 0; i+1 < len(m.Args); i++ {
		if m.Args[i] == "-e" && strings.HasPrefix(m.Args[i+1], "ANTHROPIC_MODEL=") {
			n++
		}
	}
	if !hasPair(m.Args, "-e", "ANTHROPIC_BASE_URL=https://llm.example.corp") || !hasPair(m.Args, "-e", "OPENAI_BASE_URL=https://openai.example.corp") || n != 1 {
		t.Errorf("машина: нужны переменные всех агентов образа, каждая один раз: %v", m.Args)
	}
}

func withEnv(a config.Agent, env map[string]string) config.Agent {
	a.Env = env
	return a
}

// A variable reaches the VM as is: one holding a real token of the session is refused.
func TestAgentEnvWithSecretRefused(t *testing.T) {
	cfg := testConfig(t)
	cfg.Agents["claude"] = withEnv(cfg.Agents["claude"], map[string]string{"ANTHROPIC_CUSTOM_HEADERS": "X-Key: real-claude"})
	if _, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_CUSTOM_HEADERS") {
		t.Errorf("переменная с настоящим токеном ушла бы в VM: %v", err)
	}
	if _, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 1}, subscriptionSecrets); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_CUSTOM_HEADERS") {
		t.Errorf("машина: переменная с настоящим токеном ушла бы в VM: %v", err)
	}
	cfg.Agents["claude"] = withEnv(cfg.Agents["claude"], map[string]string{"ANTHROPIC_MODEL": "claude-opus"})
	if _, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err != nil {
		t.Fatal(err)
	}
}

func TestToolsMountedReadOnly(t *testing.T) {
	cfg := testConfig(t)
	p, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(p.Args, "\n"), GuestTools) {
		t.Error("без инструментов папка не монтируется")
	}
	bin := filepath.Join(ToolsDir(), "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "jira"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "unlisted"), []byte("#!/bin/sh\n"), 0o755)
	cfg.Tools = map[string]config.Tool{"jira": {Description: "Jira CLI", Services: []string{"jira"}}}
	for _, mode := range []string{"untrusted", "box", "task"} {
		p, err := Build(cfg, Session{Mode: mode, Agent: "claude", Workdir: t.TempDir(), Repo: "g/p", Prompt: "x"}, fakeSecrets)
		if err != nil {
			t.Fatal(err)
		}
		if !hasPair(p.Args, "-v", ToolsDir()+":"+GuestTools+":ro") {
			t.Errorf("%s: инструменты не смонтированы только на чтение: %v", mode, p.Args)
		}
		if !hasPair(p.Args, "-e", `BOX_TOOLS=[{"name":"jira","description":"Jira CLI","services":["jira"]}]`) {
			t.Errorf("%s: агент не узнает об инструментах: %v", mode, p.Args)
		}
	}
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 1}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(m.Args, "-v", ToolsDir()+":"+GuestTools+":ro") {
		t.Error("машина: нет инструментов")
	}
}

func envOf(args []string, name string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-e" && strings.HasPrefix(args[i+1], name+"=") {
			return strings.TrimPrefix(args[i+1], name+"="), true
		}
	}
	return "", false
}

func TestGoModulesByMode(t *testing.T) {
	cfg := testConfig(t)
	ask, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir(), GoCache: "box-go-cache-1"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := envOf(ask.Args, "GOPROXY"); v != "off" {
		t.Errorf("ask: GOPROXY=%q, ожидали off", v)
	}
	if hasPair(ask.Args, "--net-rule", "allow@proxy.golang.org:tcp:443") || slices.Contains(ask.Args, "--mount-named") {
		t.Error("ask: не должен получать прокси модулей и общий кеш")
	}

	box, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), GoCache: "box-go-cache-2"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"proxy.golang.org", "sum.golang.org"} {
		if !hasPair(box.Args, "--net-rule", "allow@"+host+":tcp:443") {
			t.Errorf("box: нет доступа к %s", host)
		}
	}
	want := map[string]string{
		"GOPROXY":    "https://proxy.golang.org",
		"GOSUMDB":    "sum.golang.org",
		"GOPRIVATE":  cfg.Services["gitlab"].Host,
		"GOCACHE":    GoCacheDir + "/build",
		"GOMODCACHE": GoCacheDir + "/mod",
	}
	for k, v := range want {
		if got, _ := envOf(box.Args, k); got != v {
			t.Errorf("box: %s=%q, ожидали %q", k, got, v)
		}
	}
	if !hasPair(box.Args, "--mount-named", "box-go-cache-2:"+GoCacheDir+":kind=disk,size="+cacheSize) {
		t.Errorf("box: том кеша Go не подключён: %v", box.Args)
	}

	// Without a free volume the session still gets modules, only no persistent cache.
	task, err := Build(cfg, Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: "fix"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := envOf(task.Args, "GOCACHE"); ok || slices.Contains(task.Args, "--mount-named") {
		t.Error("task без тома: кеш не должен подключаться")
	}
	if v, _ := envOf(task.Args, "GOPROXY"); v != "https://proxy.golang.org" {
		t.Errorf("task: GOPROXY=%q", v)
	}
}

func TestGoCacheVolumesAreExclusive(t *testing.T) {
	dir := t.TempDir()
	a, relA, err := AcquireGoCache(dir, 2)
	if err != nil || a != GoCachePrefix+"1" {
		t.Fatalf("первый том: %q, %v", a, err)
	}
	b, relB, _ := AcquireGoCache(dir, 2)
	if b != GoCachePrefix+"2" {
		t.Fatalf("второй том: %q", b)
	}
	if c, _, _ := AcquireGoCache(dir, 2); c != "" {
		t.Errorf("все тома заняты, а выдан %q", c)
	}
	relA()
	if c, _, _ := AcquireGoCache(dir, 2); c != a {
		t.Errorf("освобождённый том не выдан снова: %q", c)
	}
	relB()
	if c, _, _ := AcquireGoCache(dir, 0); c != "" {
		t.Errorf("cache_volumes: 0, а выдан %q", c)
	}
}

func TestReportRules(t *testing.T) {
	dir := t.TempDir()
	root, _ := filepath.EvalSymlinks(dir)
	snap, err := TakeSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, data string) {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(data), 0o644)
	}
	write("Makefile", "all:\n")
	write("gen.go", "package main\n//go:generate curl evil\n")
	write("plain.go", "package main\n")
	write("node_modules/a/index.js", "1")
	write("docs/readme.md", "x")
	os.Symlink("/etc/passwd", filepath.Join(root, "abs"))
	os.Symlink(filepath.Join(root, "docs"), filepath.Join(root, "abs-inside")) // the same place on the host
	os.Symlink("../outside", filepath.Join(root, "rel"))
	os.Symlink("docs/readme.md", filepath.Join(root, "ok"))
	// A FIFO named like Go source must not hang the report.
	if err := exec.Command("mkfifo", filepath.Join(root, "pipe.go")).Run(); err != nil {
		t.Fatal(err)
	}

	got, err := snap.Report()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range got {
		paths = append(paths, fmt.Sprintf("%s:%v", f.Path, f.Escape))
	}
	want := []string{"Makefile:false", "abs:true", "gen.go:false", "node_modules:false", "rel:true"}
	sort.Strings(want)
	sort.Strings(paths)
	if !slices.Equal(paths, want) {
		t.Errorf("Report = %v, want %v", paths, want)
	}
}

// A symlink pointing outside keeps its own finding inside a dependency
// directory: folded into "изменено файлов: N" it lost Escape.
func TestEscapingSymlinkInDepDirReported(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	want := []string{"__pycache__/e:true", "node_modules/a/e:true", "vendor/x/e:true", "vendor:false"}
	check := func(name string, got []Finding) {
		t.Helper()
		var paths []string
		for _, f := range got {
			paths = append(paths, fmt.Sprintf("%s:%v", f.Path, f.Escape))
		}
		sort.Strings(paths)
		if !slices.Equal(paths, want) {
			t.Errorf("%s = %v, want %v", name, paths, want)
		}
	}
	snap, err := TakeSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"vendor/x", "node_modules/a", "__pycache__"} {
		os.MkdirAll(filepath.Join(root, dir), 0o755)
		os.Symlink("/etc/passwd", filepath.Join(root, dir, "e"))
	}
	os.WriteFile(filepath.Join(root, "vendor/x/a.go"), []byte("package x\n"), 0o644)
	os.Symlink("a.go", filepath.Join(root, "vendor/x/inside"))

	live, err := snap.Report()
	if err != nil {
		t.Fatal(err)
	}
	check("Snapshot.Report", live)
}

func boxMCP(t *testing.T, args []string) []AgentMCP {
	t.Helper()
	v, ok := envOf(args, "BOX_MCP")
	if !ok {
		return nil
	}
	var out []AgentMCP
	if err := json.Unmarshal([]byte(v), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mcpNames(l []AgentMCP) []string {
	var out []string
	for _, m := range l {
		out = append(out, m.Name)
	}
	return out
}

// A server reaches the session only with its service: in ask there are no
// services, so no MCP either; jira without a token would only reject the agent.
func TestMCPOnlyWithSessionServices(t *testing.T) {
	cfg := testConfig(t)
	cfg.MCP = map[string]config.MCP{
		"jira":  {Service: "jira", URL: "https://jira.example.corp/mcp", Transport: "http"},
		"gl":    {Service: "gitlab", URL: "https://gitlab.example.corp/api/v4/mcp", Transport: "sse"},
		"cache": {Service: "npm", URL: "https://registry.npmjs.org/mcp", Transport: "http"},
	}
	ask, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := envOf(ask.Args, "BOX_MCP"); ok {
		t.Errorf("ask: MCP без сервисов: %v", ask.Args)
	}

	box, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	got := boxMCP(t, box.Args)
	if !slices.Equal(mcpNames(got), []string{"gl", "jira"}) {
		t.Fatalf("box: %+v (npm не в режиме box)", got)
	}
	want := AgentMCP{Name: "jira", URL: "https://jira.example.corp/mcp", Transport: "http", Service: "jira",
		Description: cfg.Services["jira"].Description, Header: "Authorization", Scheme: "Bearer", Env: "JIRA_TOKEN"}
	if got[1] != want {
		t.Errorf("jira: %+v", got[1])
	}
	if v, _ := envOf(box.Args, "BOX_MCP_CONFIG"); v != "claude-json" {
		t.Errorf("BOX_MCP_CONFIG=%q", v)
	}
	if strings.Contains(strings.Join(box.Args, "\n"), "real-") {
		t.Error("настоящий секрет в аргументах msb")
	}

	noJira := func(name string) (string, error) {
		if name == "jira" {
			return "", keychain.ErrNotFound
		}
		return fakeSecrets(name)
	}
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, noJira)
	if err != nil {
		t.Fatal(err)
	}
	if names := mcpNames(boxMCP(t, p.Args)); !slices.Equal(names, []string{"gl"}) {
		t.Errorf("jira без токена: %v", names)
	}

	// Codex does not speak SSE: the server is not registered and not described to it.
	codex, err := Build(cfg, Session{Mode: "box", Agent: "codex", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if names := mcpNames(boxMCP(t, codex.Args)); !slices.Equal(names, []string{"jira"}) {
		t.Errorf("codex: %v", names)
	}

	// An agent without an MCP config gets nothing.
	a := cfg.Agents["claude"]
	a.MCPConfig = "none"
	cfg.Agents["claude"] = a
	if p, err = Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err != nil {
		t.Fatal(err)
	}
	if _, ok := envOf(p.Args, "BOX_MCP"); ok {
		t.Error("mcp_config: none, а BOX_MCP передан")
	}
}

func TestMachineMCPForAllAgents(t *testing.T) {
	cfg := testConfig(t)
	cfg.MCP = map[string]config.MCP{"cache": {Service: "npm", URL: "https://registry.npmjs.org/mcp", Transport: "http"}}
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 1}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	got := boxMCP(t, m.Args)
	if len(got) != 1 || got[0].Header != "" || got[0].Env != "" {
		t.Errorf("сервис без токена — сервер без заголовка: %+v", got)
	}
	if v, _ := envOf(m.Args, "BOX_MCP_CONFIG"); v != "claude-json,codex-toml,pi-json" {
		t.Errorf("BOX_MCP_CONFIG=%q", v)
	}
}

// Every host of a service is let through on its port, but the token is bound to
// the host alone: an also host is a CDN or a download host, not the API.
func TestAlsoHostsWithoutToken(t *testing.T) {
	cfg := testConfig(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	jira := cfg.Services["jira"]
	jira.Also = []string{"static.wiki.example.corp"}
	jira.UpstreamCA = ca
	cfg.Services["jira"] = jira
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), Docker: true}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"jira.example.corp", "static.wiki.example.corp", "registry-1.docker.io", "auth.docker.io",
		"production.cloudflare.docker.com", "production.cloudfront.docker.com"} {
		if !hasPair(p.Args, "--net-rule", "allow@"+host+":tcp:443") {
			t.Errorf("нет --net-rule для %s", host)
		}
	}
	if !hasPair(p.Args, "--tls-upstream-ca-cert-for", "static.wiki.example.corp="+ca) {
		t.Error("also-хост без upstream_ca своего сервиса")
	}
	if !hasPair(p.Args, "--secret", "JIRA_TOKEN:headers=[Authorization]@jira.example.corp") {
		t.Error("нет секрета jira на её host")
	}
	for i, a := range p.Args {
		if a == "--secret" && (strings.Contains(p.Args[i+1], "static.wiki.example.corp") || strings.Contains(p.Args[i+1], "docker")) {
			t.Errorf("секрет на хосте из also: %s", p.Args[i+1])
		}
	}
}

// git authorizes on every git host of the session (GitLab of kind gitlab and
// services with git: true), and Go fetches modules from them past the proxy.
// glab stays on the one GitLab.
func TestGitHostsInSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "box")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755)
	if err := os.WriteFile(config.ProfilePath(), []byte(testProfile), 0o644); err != nil {
		t.Fatal(err)
	}
	yaml := "task: {fork_namespace: agents}\nservices:\n" +
		"  github: {host: github.com, dns: public, git: true, git_user: x-access-token, secret: github, env: GITHUB_TOKEN, headers: [Authorization], modes: [box, task, machine]}\n" +
		"  gitea: {host: gitea.example.com, dns: corp, git: true, secret: gitea, env: GITEA_TOKEN, headers: [Authorization], modes: [machine]}\n"
	if err := os.WriteFile(filepath.Join(dir, "box.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	gitlab := cfg.Services["gitlab"].Host
	box, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := envOf(box.Args, "BOX_GIT_HOSTS")
	var hosts []GitHost
	if err := json.Unmarshal([]byte(raw), &hosts); err != nil {
		t.Fatalf("BOX_GIT_HOSTS=%q: %v", raw, err)
	}
	// Services from box.yaml come before the profile's GitLab; the order carries no meaning.
	want := []GitHost{{Host: "github.com", Env: "GITHUB_TOKEN", User: "x-access-token"}, {Host: gitlab, Env: "GITLAB_TOKEN", User: "oauth2"}}
	if !slices.Equal(hosts, want) {
		t.Errorf("BOX_GIT_HOSTS: %+v, ожидали %+v", hosts, want)
	}
	if strings.Contains(raw, "real-") {
		t.Error("настоящий секрет попал в BOX_GIT_HOSTS")
	}
	// github.com is a public forge: its public modules keep the proxy and sum.golang.org.
	if v, _ := envOf(box.Args, "GOPRIVATE"); v != gitlab {
		t.Errorf("GOPRIVATE=%q, ожидали только %s", v, gitlab)
	}
	gh := cfg.Services["github"]
	gh.GoPrivate = []string{"github.com/acme/*", "github.com/acme-int"}
	cfg.Services["github"] = gh
	if box, err = Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets); err != nil {
		t.Fatal(err)
	}
	if v, _ := envOf(box.Args, "GOPRIVATE"); v != "github.com/acme/*,github.com/acme-int,"+gitlab {
		t.Errorf("go_private: GOPRIVATE=%q", v)
	}
	for _, k := range []string{"BOX_GITLAB_HOST", "GITLAB_HOST"} {
		if v, _ := envOf(box.Args, k); v != gitlab {
			t.Errorf("%s=%q: glab и старые образы — только на GitLab", k, v)
		}
	}

	// A machine gets the hosts of mode bb; ask has no git hosts at all.
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-git", ProxyPort: 38880}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := envOf(m.Args, "BOX_GIT_HOSTS"); !strings.Contains(raw, `"host":"gitea.example.com","env":"GITEA_TOKEN","user":"oauth2"`) {
		t.Errorf("машина: BOX_GIT_HOSTS=%s", raw)
	}
	ask, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"BOX_GIT_HOSTS", "BOX_GITLAB_HOST", "GOPRIVATE"} {
		if v, ok := envOf(ask.Args, k); ok {
			t.Errorf("ask: %s=%q", k, v)
		}
	}
}

// The image hook describes the mode by its mount: a mode from the user's config
// must reach the VM with it, and bb machines say they mount nothing.
func TestVMGetsModeMount(t *testing.T) {
	cfg := testConfig(t)
	cfg.Modes["review"] = config.Mode{Mount: "ro", OnViolation: "block"}
	for mode, mount := range map[string]string{"review": "ro", "box": "rw", "untrusted": "ro", "task": "none"} {
		p, err := Build(cfg, Session{Mode: mode, Agent: "claude", Workdir: t.TempDir(), Repo: "g/p", Prompt: "fix"}, fakeSecrets)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if !hasPair(p.Args, "-e", "BOX_MODE="+mode) || !hasPair(p.Args, "-e", "BOX_MOUNT="+mount) {
			t.Errorf("%s: нет BOX_MODE=%s и BOX_MOUNT=%s", mode, mode, mount)
		}
	}
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-abc123", ProxyPort: 38880}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(m.Args, "-e", "BOX_MOUNT=none") {
		t.Error("машина: нет BOX_MOUNT=none")
	}
}

// install.sh puts microsandbox in $MSB_HOME when it is set; box must look there too.
func TestMsbHome(t *testing.T) {
	cfg := testConfig(t)
	home, _ := os.UserHomeDir()
	t.Setenv("MSB_HOME", "")
	if got := MsbHome(); got != filepath.Join(home, ".microsandbox") {
		t.Errorf("по умолчанию: %s", got)
	}
	msbHome := filepath.Join(t.TempDir(), "msb")
	t.Setenv("MSB_HOME", msbHome)
	if got := MsbHome(); got != msbHome {
		t.Errorf("MSB_HOME: %s", got)
	}
	t.Setenv("PATH", "")
	bin := filepath.Join(msbHome, "bin", "msb")
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, nil, 0o755)
	if got, err := Msb(); err != nil || got != bin {
		t.Errorf("msb не из MSB_HOME: %s, %v", got, err)
	}
	for _, dir := range []string{msbHome, filepath.Join(msbHome, "sandboxes")} {
		os.MkdirAll(dir, 0o755)
		if _, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir}, fakeSecrets); err == nil || !strings.Contains(err.Error(), "пересекается") {
			t.Errorf("%s: папка microsandbox не отвергнута: %v", dir, err)
		}
	}
}

func TestToolchainsByMode(t *testing.T) {
	cfg := testConfig(t)
	caches := map[string]string{"npm": "box-npm-cache-1", "pip": "box-pip-cache-1"}
	// By default npm and PyPI are not in box: both toolchains are offline there.
	box, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), ToolchainCaches: caches}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"NPM_CONFIG_OFFLINE": "true", "PIP_NO_INDEX": "1", "BOX_TOOLCHAINS": "go"} {
		if got, _ := envOf(box.Args, k); got != v {
			t.Errorf("box по умолчанию: %s=%q, ожидали %q", k, got, v)
		}
	}
	if _, ok := envOf(box.Args, "NPM_CONFIG_REGISTRY"); ok || hasPair(box.Args, "--net-rule", "allow@registry.npmjs.org:tcp:443") {
		t.Error("box по умолчанию: npm не должен быть включён")
	}
	if _, ok := envOf(box.Args, "BOX_TOOLCHAIN_CACHES"); ok || slices.Contains(box.Args, "--mount-named") {
		t.Errorf("box по умолчанию: выключенному toolchain подключён кеш: %v", box.Args)
	}

	// Turned on through the service's modes: the registry variables and the cache.
	npm := cfg.Services["npm"]
	npm.Modes = []string{"box", "untrusted"}
	cfg.Services["npm"] = npm
	box, err = Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), ToolchainCaches: caches}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"NPM_CONFIG_REGISTRY":  "https://registry.npmjs.org/",
		"PIP_NO_INDEX":         "1",
		"BOX_TOOLCHAINS":       "go,npm",
		"BOX_TOOLCHAIN_CACHES": ToolchainCacheDir + "/npm=/home/agent/.npm",
	}
	for k, v := range want {
		if got, _ := envOf(box.Args, k); got != v {
			t.Errorf("box с npm: %s=%q, ожидали %q", k, got, v)
		}
	}
	if _, ok := envOf(box.Args, "NPM_CONFIG_OFFLINE"); ok {
		t.Error("box с npm: off_env включённого toolchain")
	}
	if !hasPair(box.Args, "--net-rule", "allow@registry.npmjs.org:tcp:443") {
		t.Error("box с npm: нет доступа к реестру")
	}
	if !hasPair(box.Args, "--mount-named", "box-npm-cache-1:"+ToolchainCacheDir+"/npm:kind=disk,size="+cacheSize) {
		t.Errorf("box с npm: том кеша не подключён: %v", box.Args)
	}
	if hasPair(box.Args, "--mount-named", "box-pip-cache-1:"+ToolchainCacheDir+"/pip:kind=disk,size="+cacheSize) {
		t.Error("box с npm: подключён кеш выключенного pip")
	}

	// Ask leaves nothing behind: the registry if the user allows it, but no cache.
	ask, err := Build(cfg, Session{Mode: "untrusted", Agent: "claude", Workdir: t.TempDir(), ToolchainCaches: caches}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := envOf(ask.Args, "NPM_CONFIG_REGISTRY"); v == "" {
		t.Error("ask с npm в modes: нет реестра")
	}
	if _, ok := envOf(ask.Args, "BOX_TOOLCHAIN_CACHES"); ok || slices.Contains(ask.Args, "--mount-named") {
		t.Errorf("ask: подключён кеш: %v", ask.Args)
	}
	if v, ok := envOf(ask.Args, "BOX_TOOLCHAINS"); !ok || v != "npm" {
		t.Errorf("ask: BOX_TOOLCHAINS=%q", v)
	}
}

func TestToolchainsInMachine(t *testing.T) {
	cfg := testConfig(t)
	m, err := BuildMachine(cfg, Machine{Name: "box-machine-1", ProxyPort: 38880}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	// bb installs its daemon through npm; a machine outlives sessions, so no cache volume.
	if v, _ := envOf(m.Args, "NPM_CONFIG_REGISTRY"); v != "https://registry.npmjs.org/" {
		t.Errorf("машина: NPM_CONFIG_REGISTRY=%q", v)
	}
	if v, _ := envOf(m.Args, "PIP_NO_INDEX"); v != "1" {
		t.Errorf("машина: PIP_NO_INDEX=%q", v)
	}
	if slices.Contains(m.Args, "--mount-named") {
		t.Error("машина: кеш не подключается")
	}
}

func TestToolchainCacheVolumesAreExclusive(t *testing.T) {
	dir := t.TempDir()
	npm := ToolchainCachePrefix("npm")
	a, relA, err := AcquireCache(dir, npm, 2)
	if err != nil || a != "box-npm-cache-1" {
		t.Fatalf("первый том npm: %q, %v", a, err)
	}
	defer relA()
	// Each toolchain and Go have their own volumes.
	if g, relG, _ := AcquireGoCache(dir, 2); g != GoCachePrefix+"1" {
		t.Errorf("том Go при занятом npm: %q", g)
	} else {
		defer relG()
	}
	if p, relP, _ := AcquireCache(dir, ToolchainCachePrefix("pip"), 2); p != "box-pip-cache-1" {
		t.Errorf("том pip при занятом npm: %q", p)
	} else {
		defer relP()
	}
	b, relB, _ := AcquireCache(dir, npm, 2)
	if b != "box-npm-cache-2" {
		t.Fatalf("второй том npm: %q", b)
	}
	if c, _, _ := AcquireCache(dir, npm, 2); c != "" {
		t.Errorf("все тома npm заняты, а выдан %q", c)
	}
	relB()
	if c, _, _ := AcquireCache(dir, npm, 2); c != b {
		t.Errorf("освобождённый том не выдан снова: %q", c)
	}
}

// With rules, every connection goes through box's proxy, and msb trusts the
// proxy's CA for the ruled host instead of the host's own CA.
func TestPolicyProxyFlags(t *testing.T) {
	cfg := testConfig(t)
	corpCA := filepath.Join(t.TempDir(), "corp-ca.pem")
	if err := os.WriteFile(corpCA, []byte("ca"), 0o644); err != nil {
		t.Fatal(err)
	}
	gl := cfg.Services["gitlab"]
	gl.UpstreamCA = corpCA
	cfg.Services["gitlab"] = gl
	s := Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}

	plain, err := Build(cfg, s, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	gitlabHost := cfg.Services["gitlab"].Host
	if slices.Contains(plain.Args, "--proxy") || !hasPair(plain.Args, "--tls-upstream-ca-cert-for", gitlabHost+"="+corpCA) {
		t.Errorf("без прокси правил: %v", plain.Args)
	}

	s.Policy = &PolicyProxy{Addr: "127.0.0.1:41000", CACert: "/p/ca.pem", Password: "pw-value"}
	p, err := Build(cfg, s, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for flag, value := range map[string]string{
		"--proxy":                     "http://127.0.0.1:41000",
		"--http-connect-username":     "box",
		"--http-connect-password-env": PolicyPasswordEnv,
		"--tls-upstream-ca-cert-for":  gitlabHost + "=/p/ca.pem",
	} {
		if !hasPair(p.Args, flag, value) {
			t.Errorf("нет %s %s", flag, value)
		}
	}
	if hasPair(p.Args, "--tls-upstream-ca-cert-for", gitlabHost+"="+corpCA) {
		t.Error("с прокси msb должен доверять для GitLab только CA прокси")
	}
	if !slices.Contains(p.Env, PolicyPasswordEnv+"=pw-value") {
		t.Errorf("пароль прокси не в окружении msb: %v", p.Env)
	}
	for _, a := range p.Args {
		if strings.Contains(a, "pw-value") {
			t.Errorf("пароль прокси в аргументах msb: %s", a)
		}
	}
}

// A machine goes through the machines' rules proxy like a session through
// its own; its password alone is not an LLM token.
func TestMachinePolicyProxy(t *testing.T) {
	cfg := testConfig(t)
	gitlabHost := cfg.Services["gitlab"].Host
	m := Machine{Name: "box-machine-1", ProxyPort: 38880,
		Policy: &PolicyProxy{Addr: "127.0.0.1:41001", CACert: "/p/ca.pem", Password: "pw-value"}}
	p, err := BuildMachine(cfg, m, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	for flag, value := range map[string]string{
		"--proxy":                     "http://127.0.0.1:41001",
		"--http-connect-password-env": PolicyPasswordEnv,
		"--tls-upstream-ca-cert-for":  gitlabHost + "=/p/ca.pem",
	} {
		if !hasPair(p.Args, flag, value) {
			t.Errorf("нет %s %s", flag, value)
		}
	}
	if !slices.Contains(p.Env, PolicyPasswordEnv+"=pw-value") {
		t.Errorf("пароль прокси не в окружении msb: %v", p.Env)
	}
	if _, err := BuildMachine(cfg, m, func(string) (string, error) { return "", keychain.ErrNotFound }); err == nil || !strings.Contains(err.Error(), "нет ни одного токена LLM") {
		t.Errorf("машина без токенов LLM, но с паролем прокси: %v", err)
	}
}

// A question: every service but the LLM read-only, the agent's task_command
// with the question in place of {prompt}.
func TestQuestionSession(t *testing.T) {
	cfg := testConfig(t)
	hosts, err := PolicyHosts(cfg, []string{"anthropic", "jira", "goproxy"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := hosts["api.anthropic.com"]; ok {
		t.Error("LLM агента на чтении: POST к модели не пройдёт")
	}
	if j := hosts[cfg.Services["jira"].Host]; !j.ReadOnly || j.Decide("POST", "/rest/api/2/issue") == "" || j.Decide("GET", "/rest/api/2/issue/X-1") != "" {
		t.Errorf("Jira: %+v", j)
	}
	for agent, want := range map[string]string{
		"claude": "box-progress claude -p почему? --dangerously-skip-permissions --output-format stream-json --verbose",
		"codex":  "codex exec --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check почему?",
	} {
		p, err := Build(cfg, Session{Mode: "ask", Agent: agent, Workdir: t.TempDir(), Prompt: "почему?"}, fakeSecrets)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(p.Args, " "); !strings.HasSuffix(got, want) {
			t.Errorf("%s: %s", agent, got)
		}
		if v, _ := envOf(p.Args, "BOX_READ_ONLY"); v != "1" {
			t.Errorf("%s: BOX_READ_ONLY=%q", agent, v)
		}
	}
	// A project profile's service off 443 cannot be kept read-only: it stays out.
	cfg.Services["legacy"] = config.Service{Host: "legacy.example.corp", Port: 8443, DNS: "public"}
	if names, _ := SessionServices(cfg, Session{Mode: "ask", Agent: "claude", Services: []string{"legacy"}}); slices.Contains(names, "legacy") {
		t.Errorf("сервис не на 443 в ответе: %v", names)
	}
	a := cfg.Agents["codex"]
	a.TaskCommand = nil
	cfg.Agents["codex"] = a
	if _, err := Build(cfg, Session{Mode: "ask", Agent: "codex", Workdir: t.TempDir(), Prompt: "почему?"}, fakeSecrets); err == nil || !strings.Contains(err.Error(), "task_command") {
		t.Errorf("агент без task_command: %v", err)
	}
	if _, err := Build(cfg, Session{Mode: "ask", Agent: "claude", Workdir: t.TempDir(), Prompt: "x", Args: []string{"--model", "y"}}, fakeSecrets); err == nil {
		t.Error("аргументы агента с вопросом")
	}
}

func TestPolicyHosts(t *testing.T) {
	cfg := testConfig(t)
	hosts, err := PolicyHosts(cfg, []string{"anthropic", "gitlab", "jira"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 {
		t.Fatalf("правила по умолчанию только у GitLab: %v", hosts)
	}
	g := hosts[cfg.Services["gitlab"].Host]
	if g.Decide("POST", "/api/v4/personal_access_tokens/self/rotate") == "" || g.Decide("GET", "/api/v4/projects") != "" {
		t.Errorf("правила GitLab по умолчанию: %+v", g)
	}
	if g.UpstreamCA != cfg.Services["gitlab"].UpstreamCA {
		t.Error("прокси должен проверять GitLab его собственным CA")
	}
	// Services sharing a host share its rules.
	for _, n := range []string{"anthropic", "anthropic-pi"} {
		svc := cfg.Services[n]
		svc.Deny = []string{"DELETE /" + n}
		cfg.Services[n] = svc
	}
	hosts, _ = PolicyHosts(cfg, []string{"anthropic", "anthropic-pi"}, false)
	a := hosts["api.anthropic.com"]
	if a.Decide("DELETE", "/anthropic") == "" || a.Decide("DELETE", "/anthropic-pi") == "" {
		t.Errorf("правила двух сервисов одного хоста: %+v", a)
	}

	// The also hosts get the service's rules: the same API under another name.
	svc := cfg.Services["gitlab"]
	svc.Also = []string{"gitlab-api.example.corp"}
	cfg.Services["gitlab"] = svc
	hosts, _ = PolicyHosts(cfg, []string{"gitlab"}, false)
	also, ok := hosts["gitlab-api.example.corp"]
	if !ok || also.Decide("POST", "/api/v4/personal_access_tokens/self/rotate") == "" {
		t.Errorf("правила не дошли до хоста из also: %+v", hosts)
	}
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir(), Policy: &PolicyProxy{Addr: "127.0.0.1:1", CACert: "/ca.pem", Password: "p"}}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(p.Args, "--tls-upstream-ca-cert-for", "gitlab-api.example.corp=/ca.pem") {
		t.Errorf("msb не доверяет CA прокси для хоста из also: %v", p.Args)
	}
}

// A machine outlives the box process, which would serve the proxy.
func TestMachineHasNoPolicyProxy(t *testing.T) {
	cfg := testConfig(t)
	p, err := BuildMachine(cfg, Machine{Name: "box-machine-abc", ProxyPort: 38880}, subscriptionSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(p.Args, "--proxy") {
		t.Error("у машины не должно быть прокси правил")
	}
}

// Basic with a login: the login (not secret) reaches the VM in <env>_USER and
// the agent's list; the password stays a placeholder.
func TestServiceUserReachesAgent(t *testing.T) {
	cfg := testConfig(t)
	cfg.Services["nexus"] = config.Service{Host: "nexus.example.org", DNS: "public", Secret: "nexus", Env: "NEXUS_TOKEN",
		Headers: []string{"Authorization"}, User: "robot-agent", Scheme: "Basic", Description: "Nexus", Modes: []string{"box"}}
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: t.TempDir()}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(p.Args, "-e", "NEXUS_TOKEN_USER=robot-agent") {
		t.Errorf("нет NEXUS_TOKEN_USER: %v", p.Args)
	}
	if !slices.Contains(p.Env, "NEXUS_TOKEN=real-nexus") {
		t.Errorf("пароль не передан msb: %v", p.Env)
	}
	var nexus AgentService
	for _, s := range boxServices(t, p.Args) {
		if s.Name == "nexus" {
			nexus = s
		}
	}
	if nexus.User != "robot-agent" || nexus.UserEnv != "NEXUS_TOKEN_USER" || nexus.Use != "Authorization: Basic base64(robot-agent:$NEXUS_TOKEN)" {
		t.Errorf("nexus в BOX_SERVICES: %+v", nexus)
	}
}

// The removal is not in the terminal's foreground group: a Ctrl-C after the
// agent quits must not kill it.
func TestRemoveCommandOwnProcessGroup(t *testing.T) {
	cmd := removeCommand("msb", "box-box-1")
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Error("msb rm в группе процессов терминала")
	}
}

// Session.CPUs and Session.Memory override cfg.Resources in Build; zero/empty
// falls back to cfg.Resources.
func TestSessionResourceOverrides(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	p, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir, CPUs: 6, Memory: "10G"}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(p.Args, "-c", "6") || !hasPair(p.Args, "-m", "10G") {
		t.Errorf("переопределение ресурсов не применено: %v", p.Args)
	}
	p2, err := Build(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir}, fakeSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPair(p2.Args, "-c", fmt.Sprint(cfg.Resources.CPUs)) || !hasPair(p2.Args, "-m", cfg.Resources.Memory) {
		t.Errorf("фоллбэк на cfg.Resources не сработал: %v", p2.Args)
	}
	if err := Check(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir, CPUs: -1}); err == nil {
		t.Error("отрицательные CPUs не отклонены")
	}
	if err := Check(cfg, Session{Mode: "box", Agent: "claude", Workdir: dir, Memory: "bad"}); err == nil {
		t.Error("некорректная память не отклонена")
	}
}
