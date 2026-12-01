package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"box/internal/sandbox"
)

// parseTask parses a box task command line the way session does.
func parseTask(args []string, stdin io.Reader) ([]sandbox.Session, error) {
	fs := flag.NewFlagSet("task", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	detach := fs.Bool("d", false, "")
	var o taskOptions
	o.register(fs)
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return taskSessions(sandbox.Session{Mode: "task"}, o, fs.Args(), *detach, set, stdin)
}

func TestTaskFlags(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "task.md")
	if err := os.WriteFile(file, []byte("\n  почини флаки-тест\nподробности\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.md")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big.md")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", maxTaskFile+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args  []string
		stdin string
		want  string // error substring; "" — must parse
		check func(t *testing.T, s []sandbox.Session)
	}{
		{args: []string{"--repo", "g/p", "почини", "тест"}, check: func(t *testing.T, s []sandbox.Session) {
			if len(s) != 1 || s[0].Repo != "g/p" || s[0].Prompt != "почини тест" || s[0].Detach {
				t.Errorf("%+v", s)
			}
		}},
		{args: []string{"--repo", "g/p", "--file", file}, check: func(t *testing.T, s []sandbox.Session) {
			if s[0].Prompt != "почини флаки-тест\nподробности" {
				t.Errorf("--file: %q", s[0].Prompt)
			}
		}},
		{args: []string{"--repo", "g/p", "--file", "-"}, stdin: "из stdin\n", check: func(t *testing.T, s []sandbox.Session) {
			if s[0].Prompt != "из stdin" {
				t.Errorf("--file -: %q", s[0].Prompt)
			}
		}},
		{args: []string{"--repo", "g/p", "--file", file, "и текст"}, want: "либо в аргументах, либо в --file"},
		{args: []string{"--repo", "g/p", "--file", empty}, want: "пустая задача"},
		{args: []string{"--repo", "g/p", "--file", big}, want: "больше 64 КБ"},
		{args: []string{"--repo", "g/p", "--file", filepath.Join(dir, "nope")}, want: "--file"},
		{args: []string{"--repo", "g/p", "--issue", "12"}, check: func(t *testing.T, s []sandbox.Session) {
			if s[0].Issue != 12 || s[0].Prompt != "" {
				t.Errorf("%+v", s[0])
			}
		}},
		{args: []string{"--repo", "g/p", "--issue", "12", "только бэкенд"}, check: func(t *testing.T, s []sandbox.Session) {
			if s[0].Issue != 12 || s[0].Prompt != "только бэкенд" {
				t.Errorf("issue с указаниями: %+v", s[0])
			}
		}},
		{args: []string{"--repo", "g/p", "--issue", "0"}, want: "больше 0"},
		{args: []string{"--repo", "g/p", "--issue", "x"}, want: "invalid value"},
		{args: []string{"--repo", "g/p", "--jira", "SHOP-42", "--timeout", "30m", "--branch", "agent/shop-42"}, check: func(t *testing.T, s []sandbox.Session) {
			if s[0].Jira != "SHOP-42" || s[0].Timeout != 30*time.Minute || s[0].Branch != "agent/shop-42" {
				t.Errorf("%+v", s[0])
			}
		}},
		{args: []string{"--repo", "g/p", "--jira", "shop42"}, want: "PROJ-123"},
		{args: []string{"--repo", "g/p", "--jira", ""}, want: "PROJ-123"},
		{args: []string{"--repo", "g/p", "--mr", "5"}, check: func(t *testing.T, s []sandbox.Session) {
			if s[0].MR != 5 {
				t.Errorf("%+v", s[0])
			}
		}},
		{args: []string{"--repo", "g/p", "--mr", "5", "--branch", "x"}, want: "--branch не нужен"},
		{args: []string{"--repo", "g/p", "--mr", "5", "--issue", "3"}, want: "что-то одно"},
		{args: []string{"--repo", "g/p", "--jira", "A-1", "--issue", "3"}, want: "что-то одно"},
		{args: []string{"--repo", "g/p", "--branch", "a b", "x"}, want: "check-ref-format"},
		{args: []string{"--repo", "g/p", "--branch", "", "x"}, want: "пустое имя"},
		{args: []string{"--repo", "g/p", "--timeout", "30", "x"}, want: "invalid value"},
		{args: []string{"--repo", "g/p", "--timeout", "1m", "x"}, want: "не меньше"},
		{args: []string{"--repo", "g/p"}, want: "нет задачи"},
		{args: []string{"почини"}, want: "нужен --repo"},
		{args: []string{"--repo", "project", "x"}, want: "--repo"},
		// --repo is repeatable: one background task per repo.
		{args: []string{"-d", "--repo", "g/a", "--repo", "g/b", "обнови зависимости"}, check: func(t *testing.T, s []sandbox.Session) {
			if len(s) != 2 || s[0].Repo != "g/a" || s[1].Repo != "g/b" || !s[0].Detach || !s[1].Detach || s[1].Prompt != "обнови зависимости" {
				t.Errorf("%+v", s)
			}
		}},
		{args: []string{"-d", "--repo", "g/a", "--repo", "g/b", "--jira", "SHOP-1"}, check: func(t *testing.T, s []sandbox.Session) {
			if len(s) != 2 || s[1].Jira != "SHOP-1" {
				t.Errorf("%+v", s)
			}
		}},
		{args: []string{"--repo", "g/a", "--repo", "g/b", "x"}, want: "добавьте -d"},
		{args: []string{"-d", "--repo", "g/a", "--repo", "g/a", "x"}, want: "дважды"},
		{args: []string{"-d", "--repo", "g/a", "--repo", "g/b", "--issue", "3"}, want: "один --repo"},
		{args: []string{"-d", "--repo", "g/a", "--repo", "g/b", "--mr", "3"}, want: "один --repo"},
	} {
		s, err := parseTask(tc.args, strings.NewReader(tc.stdin))
		name := strings.Join(tc.args, " ")
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: ждали ошибку с %q, получено %v", name, tc.want, err)
		case tc.check != nil:
			tc.check(t, s)
		}
	}
}

// Task flags are refused in other modes, and the task is checked before the
// session is prepared (DNS, tokens, an image build).
func TestTaskFlagsInSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	installRepoProfile(t)
	if err := run([]string{"--untrusted", "--agent", "claude", "--repo", "g/p"}); err == nil || !strings.Contains(err.Error(), "только с box task") {
		t.Errorf("ask --repo: %v", err)
	}
	if err := run([]string{"--agent", "claude", "--timeout", "30m"}); err == nil || !strings.Contains(err.Error(), "только с box task") {
		t.Errorf("box --timeout: %v", err)
	}
	dir := filepath.Join(home, ".config", "box")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := "task: {fork_namespace: agents}\nservices: {github: {kind: \"\"}}\n"
	if err := os.WriteFile(filepath.Join(dir, "box.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"task", "--agent", "claude", "--repo", "g/p", "--jira", "SHOP-1"}); err == nil || !strings.Contains(err.Error(), "нет сервиса Jira") {
		t.Errorf("--jira без сервиса Jira: %v", err)
	}
}

func TestTaskState(t *testing.T) {
	const mr = "https://gitlab.example.corp/g/p/-/merge_requests/7"
	for _, tc := range []struct {
		name, log, state, mr string
	}{
		{"done", "box: клонирую g/p\nagent output\n!7 Draft: x\n " + mr + "\nbox: MR: " + mr + "\n", taskDone, mr},
		{"partial", "box: агент завершился с кодом 1 — сохраняю то, что он успел\nbox: MR: " + mr + "\n", taskPartial, mr},
		{"no changes", "box: агент ничего не изменил — MR не создаю\n", taskNoChanges, ""},
		{"failed", "box: клонирую g/p\nfatal: could not read\n", taskFailed, ""},
		{"empty", "", taskFailed, ""},
		// The agent prints to the same log: a link to another host is not taken.
		{"foreign host", "box: MR: https://evil.example.com/g/p/-/merge_requests/1\n", taskFailed, ""},
		{"last wins", "box: MR: https://gitlab.example.corp/g/p/-/merge_requests/1\nbox: MR: " + mr + "\n", taskDone, mr},
		{"not a marker", "echo box: MR: " + mr + "\n", taskFailed, ""},
		{"crlf", "box: MR: " + mr + "\r\n", taskDone, mr},
		// The agent read box-task: its echo lines are in the log, but not as markers.
		{"echo of partial", `    echo "box: агент завершился с кодом $rc — сохраняю то, что он успел" >&2` + "\nbox: MR: " + mr + "\n", taskDone, mr},
		{"echo of no changes", `    echo "box: агент ничего не изменил — MR не создаю"` + "\n", taskFailed, ""},
	} {
		state, gotMR := taskState(tc.log, "gitlab.example.corp")
		if state != tc.state || gotMR != tc.mr {
			t.Errorf("%s: %q %q, ждали %q %q", tc.name, state, gotMR, tc.state, tc.mr)
		}
	}
}

func TestRepoLabelAndPsLine(t *testing.T) {
	inspect := []byte(`{"name":"box-task-1","config":{"labels":{"box-repo":"g/sub/p"},"env":[]},"status":"Stopped"}`)
	if got := repoLabel(inspect); got != "g/sub/p" {
		t.Errorf("repoLabel: %q", got)
	}
	if got := repoLabel([]byte("not json")); got != "" {
		t.Errorf("repoLabel(мусор): %q", got)
	}
	line := psLine("box-task-101010-0a0a", &taskResult{State: taskDone, Repo: "g/p", MR: "https://h/g/p/-/merge_requests/7"})
	if !strings.Contains(line, "готово") || !strings.Contains(line, "g/p") || !strings.HasSuffix(line, "https://h/g/p/-/merge_requests/7") {
		t.Errorf("psLine: %q", line)
	}
	if line := psLine("box-box-101010-0a0a", nil); !strings.Contains(line, "box logs box-box-101010-0a0a") {
		t.Errorf("psLine без задачи: %q", line)
	}
}

func TestCleanRejectsPositionalArguments(t *testing.T) {
	log := fakeMsb(t, "")
	t.Setenv("FAKE_MSB_LS", `[{"name":"box-box-1","status":"Stopped"}]`)
	for _, args := range [][]string{{"extra"}, {"--running", "extra"}, {"--", "extra"}, {"--runing"}} {
		if err := run(append([]string{"clean"}, args...)); err == nil {
			t.Errorf("box clean %v: ожидали ошибку", args)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Errorf("при лишнем аргументе box clean обратился к msb: %v", err)
	}
}

// A sandbox msb did not remove is not reported as removed: box clean names it
// and fails, after removing the rest.
func TestCleanReportsFailedRemoval(t *testing.T) {
	log := fakeMsb(t, "")
	t.Setenv("FAKE_MSB_LS", `[{"name":"box-box-1","status":"Stopped"},{"name":"box-box-2","status":"Stopped"}]`)
	t.Setenv("FAKE_MSB_RM_FAIL", "box-box-1")
	var err error
	out := captureStdout(t, func() error { err = run([]string{"clean"}); return nil })
	if err == nil || !strings.Contains(err.Error(), "box-box-1") || strings.Contains(err.Error(), "box-box-2") {
		t.Errorf("box clean при сбое msb rm: %v", err)
	}
	if strings.Contains(out, "удалена box-box-1") || !strings.Contains(out, "удалена box-box-2") {
		t.Errorf("вывод box clean: %q", out)
	}
	if got := readLines(t, log); !slices.Contains(got, "rm -f -q box-box-1") || !slices.Contains(got, "rm -f -q box-box-2") {
		t.Errorf("команды msb: %q", got)
	}
	t.Setenv("FAKE_MSB_RM_FAIL", "")
	if err := run([]string{"clean"}); err != nil {
		t.Errorf("box clean без сбоев: %v", err)
	}
}

func TestCleanState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	log := fakeMsb(t, "")
	const volume = "box-state-claude-ffffffffffff"
	t.Setenv("FAKE_MSB_VOLUME_LS", `[{"name":"`+volume+`"}]`)

	if err := run([]string{"clean", "state", "--all"}); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, log); !slices.Equal(got, []string{"volume ls --format json", "volume rm -q " + volume}) {
		t.Errorf("box clean state: команды msb %q", got)
	}
}

// A VM that is still booting is alive for every command that asks, and when
// msb cannot answer the destructive ones refuse instead of guessing.
func TestSessionLiveness(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	log := fakeMsb(t, "")
	t.Setenv("FAKE_MSB_LS", `[{"name":"box-box-1","status":"Starting"},{"name":"box-box-2","status":"Stopped"},`+
		`{"name":"box-box-3","status":"Created"},{"name":"box-machine-m1","status":"Starting"}]`)

	ended, active, err := sessionSandboxes()
	if err != nil || !slices.Equal(ended, []string{"box-box-2"}) || !slices.Equal(active, []string{"box-box-1", "box-box-3"}) {
		t.Fatalf("закончились %v, идут %v, %v", ended, active, err)
	}
	if err := clean(nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(readLines(t, log), "\n"); !strings.Contains(got, "rm -f -q box-box-2") || strings.Contains(got, "rm -f -q box-box-1") {
		t.Errorf("box clean:\n%s", got)
	}
	if !otherSessionsRunning() {
		t.Error("загружающаяся машина держит токен")
	}

	t.Setenv("FAKE_MSB_LS_FAIL", "1")
	if err := clean(nil); err == nil {
		t.Error("box clean без ответа msb")
	}
	if !otherSessionsRunning() {
		t.Error("без ответа msb токен не трогают")
	}
}

// box promises a notification only where it can show one: on Linux that is
// notify-send, and without it the end of a task was announced and never came.
func TestNotifier(t *testing.T) {
	found := func(string) (string, error) { return "/usr/bin/notify-send", nil }
	missing := func(string) (string, error) { return "", errors.New("not found") }
	if n := notifier("darwin", missing); n == nil || n("t", "x").Args[0] != "osascript" {
		t.Error("macOS: нужен osascript")
	}
	if n := notifier("linux", missing); n != nil {
		t.Error("Linux без notify-send: уведомлять нечем")
	}
	n := notifier("linux", found)
	if n == nil {
		t.Fatal("Linux с notify-send")
	}
	// Title and text are plain arguments after "--": the MR link comes from the VM.
	if args := n("-t box", "готово").Args; strings.Join(args[len(args)-3:], " ") != "-- -t box готово" {
		t.Errorf("аргументы notify-send: %q", args)
	}
	if notifier("freebsd", found) != nil {
		t.Error("другие системы: уведомлять нечем")
	}
}

func TestPostWebhook(t *testing.T) {
	var got map[string]string
	client := fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s", r.Method, r.Header.Get("Content-Type"))
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	r := taskResult{Name: "box-task-1", Repo: "g/p", State: taskPartial, MR: "https://h/g/p/-/merge_requests/7"}
	if err := postWebhook(client, fakeURL+"/hooks/x", r); err != nil {
		t.Fatal(err)
	}
	if got["text"] != "box: задача в g/p — не завершено: https://h/g/p/-/merge_requests/7" {
		t.Errorf("текст: %q", got["text"])
	}
	if err := postWebhook(client, strings.Replace(fakeURL, "https", "http", 1), r); err == nil {
		t.Error("http-вебхук должен быть отклонён")
	}
	fail := fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	if err := postWebhook(fail, fakeURL, r); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("403: %v", err)
	}
}

func TestSandboxStatuses(t *testing.T) {
	st, err := parseStatuses([]byte(`[{"created_at":"2026-11-18T09:10:27Z","image":"box-claude:latest","name":"box-task-1","status":"Starting"},
		{"name":"box-task-2","status":"Stopped"},{"name":"box-task-3","status":"Crashed"},{"name":"box-task-4","status":"Running"}]`))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"box-task-1": true, "box-task-2": false, "box-task-3": false, "box-task-4": true, "box-task-gone": false} {
		if got := activeStatus(st[name]); got != want {
			t.Errorf("%s (%q): %v", name, st[name], got)
		}
	}
	if _, err := parseStatuses([]byte("error: msb")); err == nil {
		t.Error("мусор вместо JSON: ждали ошибку")
	}
}

func TestGitlabPath(t *testing.T) {
	for remote, want := range map[string]string{
		"https://gitlab.example.corp/ecom/backend/svc.git": "ecom/backend/svc",
		"https://gitlab.example.corp/ecom/svc":             "ecom/svc",
		"git@gitlab.example.corp:ecom/svc.git":             "ecom/svc",
		"ssh://git@gitlab.example.corp:2222/ecom/svc.git":  "ecom/svc",
		"https://oauth2:x@GITLAB.example.corp/ecom/svc/":   "ecom/svc",
		"git@github.com:ecom/svc.git":                      "",
		"https://gitlab.example.corp/svc":                  "",
		"/local/path/svc":                                  "",
	} {
		if got := gitlabPath(remote, "gitlab.example.corp"); got != want {
			t.Errorf("%s: %q, ожидали %q", remote, got, want)
		}
	}
}

// box task "задача" in a clone: the repo is origin's on the GitLab of the
// config, before other remotes.
func TestRepoOfFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := testConfig(t)
	dir := t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	git("init", "-q")
	if _, err := repoOfFolder(cfg, dir); err == nil || !strings.Contains(err.Error(), "нет remote") {
		t.Errorf("без remote: %v", err)
	}
	host := cfg.Services[cfg.ServicesOfKind("gitlab")[0]].Host
	git("remote", "add", "fork", "https://"+host+"/me/svc.git")
	git("remote", "add", "origin", "git@"+host+":ecom/svc.git")
	git("remote", "add", "gh", "git@github.com:x/y.git")
	if repo, err := repoOfFolder(cfg, dir); err != nil || repo != "ecom/svc" {
		t.Errorf("репо: %q %v", repo, err)
	}
}

func TestCleanPreservesRecoverableTasks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	log := fakeMsb(t, "")
	t.Setenv("FAKE_MSB_LS", `[{"name":"box-task-1","status":"Stopped"},{"name":"box-task-2","status":"Stopped"}]`)
	if err := os.MkdirAll(sessionLogDir(), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"box-task-1", "box-task-2", "box-ask-3"} {
		if err := os.WriteFile(sessionLogPath(name), []byte("result"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := clean(nil); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"clean", "session", "box-task-1"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(readLines(t, log), "\n"); strings.Count(got, "rm -f") != 1 || !strings.Contains(got, "rm -f -q box-task-1") {
		t.Fatal(got)
	}
	for _, name := range []string{"box-task-2", "box-ask-3"} {
		if _, err := os.Stat(sessionLogPath(name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(sessionLogPath("box-task-1")); !os.IsNotExist(err) {
		t.Fatalf("target log: %v", err)
	}
}
