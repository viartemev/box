package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"box/internal/config"
	"box/internal/sandbox"
)

// fakeMsb puts a msb on PATH that logs every call, one line per call, and
// boots nothing. touch: a file that `msb run` creates, as an agent would.
// `msb ls` prints $FAKE_MSB_LS ([] by default) or fails with $FAKE_MSB_LS_FAIL.
// `msb volume ls` prints $FAKE_MSB_VOLUME_LS ([] by default).
// `msb rm -f -q <name>` fails for the sandbox named in $FAKE_MSB_RM_FAIL.
func fakeMsb(t *testing.T, touch string) (log string) {
	t.Helper()
	bin := t.TempDir()
	log = filepath.Join(bin, "msb.log")
	script := `#!/bin/sh
echo "$*" >> "` + log + `"
case "$1" in
  ls) [ -n "$FAKE_MSB_LS_FAIL" ] && exit 1; printf '%s\n' "${FAKE_MSB_LS:-[]}" ;;
  volume) [ "$2" = ls ] && printf '%s\n' "${FAKE_MSB_VOLUME_LS:-[]}" ;;
  run) [ -n "` + touch + `" ] && echo 'all:' > "` + touch + `" ;;
  rm) [ -n "$FAKE_MSB_RM_FAIL" ] && [ "$4" = "$FAKE_MSB_RM_FAIL" ] && { echo "sandbox is busy" >&2; exit 1; } ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "msb"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// box prefers the msb in MSB_HOME to PATH: without this a test that keeps
	// the real HOME would run, and box clean would remove, the real thing.
	t.Setenv("MSB_HOME", t.TempDir())
	return log
}

// fakeSelf stands in for the box binary of a background session: it keeps
// what `box __session` was handed on stdin, one file per session, and runs
// nothing. The sessions are returned once all n have been started.
func fakeSelf(t *testing.T, n int) func() []backgroundSession {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n[ \"$1\" = __session ] && cat > \"" + dir + "/$$.tmp\" && mv \"" + dir + "/$$.tmp\" \"" + dir + "/$$.json\"\n"
	path := filepath.Join(dir, "box")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := selfExecutable
	selfExecutable = func() (string, error) { return path, nil }
	t.Cleanup(func() { selfExecutable = old })
	// A desktop notification of a test must not pop up on the developer's screen.
	for _, name := range []string{"osascript", "notify-send"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []backgroundSession {
		t.Helper()
		var files []string
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if files, _ = filepath.Glob(filepath.Join(dir, "*.json")); len(files) >= n {
				break
			}
		}
		var out []backgroundSession
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var b backgroundSession
			if err := json.Unmarshal(data, &b); err != nil {
				t.Fatalf("%s: %v", data, err)
			}
			out = append(out, b)
		}
		if len(out) != n {
			t.Fatalf("сессий в фоне %d, ждали %d", len(out), n)
		}
		return out
	}
}

// runBackground hands a session to backgroundChild as `box __session` gets it.
func runBackground(t *testing.T, b backgroundSession) {
	t.Helper()
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := backgroundChild(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
}

// preparedSessions replaces prepare with one that hands out a token for every
// secret, and returns the sessions it saw.
func preparedSessions(t *testing.T) *[]sandbox.Session {
	t.Helper()
	var seen []sandbox.Session
	old := prepareSession
	prepareSession = func(_ *config.Config, s *sandbox.Session) (sandbox.Secrets, error) {
		seen = append(seen, *s)
		return func(string) (string, error) { return "token", nil }, nil
	}
	oldInteractive := prepareInteractiveSession
	prepareInteractiveSession = func(*config.Config, string) error { return nil }
	t.Cleanup(func() {
		prepareSession = old
		prepareInteractiveSession = oldInteractive
	})
	return &seen
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// Every task of a multi-repo box task -d is a session of its own, run by its
// own box process like a task in a terminal: with a rules proxy, without
// msb's -d, and with a start and an end in the journal.
func TestMultiRepoTasksInBackground(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755); err != nil {
		t.Fatal(err)
	}
	profile := "dns: {corp: 10.0.0.53}\nservices:\n  gitlab: {kind: gitlab, host: gitlab.example.corp, description: GitLab, dns: corp, secret: gitlab, env: GITLAB_TOKEN, headers: [Authorization], modes: [box, task, machine], deny: [\"* /api/v4/personal_access_tokens*\"]}\n"
	os.WriteFile(config.ProfilePath(), []byte(profile), 0o644)
	os.WriteFile(filepath.Join(config.Dir(), "box.yaml"), []byte("task:\n  fork_namespace: agents\n"), 0o644)
	msbLog := fakeMsb(t, "")
	started := fakeSelf(t, 2)
	preparedSessions(t)

	if err := run([]string{"task", "-d", "--agent", "claude", "--repo", "g/a", "--repo", "g/b", "почини тест"}); err != nil {
		t.Fatal(err)
	}
	// box itself boots nothing: the sessions do.
	if data, _ := os.ReadFile(msbLog); strings.Contains(string(data), "run ") {
		t.Fatalf("box task -d сам запустил VM: %s", data)
	}
	tasks := started()
	if tasks[0].Session.Name == tasks[1].Session.Name {
		t.Fatalf("у задач одно имя: %s", tasks[0].Session.Name)
	}
	before, err := readJournal(journalPath())
	if err != nil || len(before) != 2 || before[0].Event != eventStart || before[1].Event != eventStart {
		t.Fatalf("dispatch journal: %+v, %v", before, err)
	}
	for _, b := range tasks {
		if _, err := os.Stat(sessionLogPath(b.Session.Name)); err != nil {
			t.Errorf("нет лога задачи: %v", err)
		}
		runBackground(t, b)
	}
	var runs []string
	for _, l := range readLines(t, msbLog) {
		if strings.HasPrefix(l, "run ") {
			runs = append(runs, l)
		}
	}
	if len(runs) != 2 {
		t.Fatalf("msb run: %q", runs)
	}
	for _, r := range runs {
		if !strings.Contains(r, "--proxy http://127.0.0.1:") {
			t.Errorf("задача без прокси правил: %s", r)
		}
		if strings.Contains(r, " -d ") {
			t.Errorf("VM отсоединена от своего box: %s", r)
		}
		// codex exec waits for its stdin to end: in the background it never does.
		if !strings.Contains(r, ` sh -c exec "$@" </dev/null sh box-task box-progress claude `) {
			t.Errorf("задача в фоне со stdin: %s", r)
		}
	}
	events, err := readJournal(journalPath())
	if err != nil {
		t.Fatal(err)
	}
	var repos, ended []string
	for _, e := range events {
		switch {
		case e.Event == eventStart && e.Detached:
			repos = append(repos, e.Repo)
		case e.Event == eventEnd && e.Outcome != "" && e.Exit != nil:
			ended = append(ended, e.Repo)
		}
	}
	slices.Sort(repos)
	slices.Sort(ended)
	if want := []string{"g/a", "g/b"}; !slices.Equal(repos, want) || !slices.Equal(ended, want) {
		t.Errorf("в журнале начаты %v, закончены %v", repos, ended)
	}
}

// The project profile is looked up by the folder on the command line, through
// the real session path, not by the folder box was started in.
func TestProfileOfFolderArgument(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	writeProfile(t, "p.yaml", "path: "+project+"\ndocker: true\n")
	var seen *sandbox.Session
	old := prepareSession
	prepareSession = func(_ *config.Config, s *sandbox.Session) (sandbox.Secrets, error) {
		seen = s
		return nil, errPrepared
	}
	t.Cleanup(func() { prepareSession = old })
	if err := run([]string{"--untrusted", "--agent", "claude", project}); err != errPrepared {
		t.Fatal(err)
	}
	if seen == nil || !seen.Docker {
		t.Errorf("профиль папки не применён: %+v", seen)
	}
}

// Flags after the folder or the question count as flags, not as its words.
func TestFlagsAfterText(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	var seen []sandbox.Session
	old := prepareSession
	prepareSession = func(_ *config.Config, s *sandbox.Session) (sandbox.Secrets, error) {
		seen = append(seen, *s)
		return nil, errPrepared
	}
	t.Cleanup(func() { prepareSession = old })
	if err := run([]string{project, "--untrusted", "--docker", "--agent", "claude", "--", "--resume"}); err != errPrepared {
		t.Fatal(err)
	}
	if s := seen[0]; s.Mode != "untrusted" || !s.Docker || s.Workdir != project || !slices.Equal(s.Args, []string{"--resume"}) {
		t.Errorf("box папка --флаги: %+v", s)
	}
	for _, args := range [][]string{
		{"task", "--repo", "g/p", "почини", "--", "--resume"},
		{"ask", "что", "--", "x"},
	} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "после --") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// What a signal does depends on where the session is.
func TestSignalGuard(t *testing.T) {
	exited := -1
	g := &signalGuard{exit: func(code int) { exited = code }}
	var undone []string
	g.onAbort(func() { undone = append(undone, "copy") })
	forget := g.onAbort(func() { undone = append(undone, "dropped") })
	g.onAbort(func() { undone = append(undone, "proxy") })
	forget()

	// Before the VM: undo in reverse order, exit 128+signal.
	g.handle(syscall.SIGTERM)
	if exited != 143 || !slices.Equal(undone, []string{"proxy", "copy"}) {
		t.Fatalf("до старта VM: код %d, отменено %v", exited, undone)
	}

	// While msb runs: SIGTERM goes to it, SIGINT does not (the terminal sent it already).
	exited, undone = -1, nil
	child := exec.Command("sleep", "30")
	if err := g.boot(func() (*os.Process, error) { err := child.Start(); return child.Process, err }); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	g.handle(os.Interrupt)
	select {
	case err := <-done:
		t.Fatalf("SIGINT передан msb: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	g.handle(syscall.SIGTERM)
	select {
	case err := <-done:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
			t.Errorf("msb завершился так: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM не дошёл до msb")
	}
	g.exited()

	// After msb: box is cleaning up, nothing is undone and box does not exit.
	g.handle(syscall.SIGHUP)
	if exited != -1 || undone != nil {
		t.Errorf("после сессии: код %d, отменено %v", exited, undone)
	}
}

// box ask "вопрос": the ask mode with the agent's task_command, the services of
// box read-only through the rules proxy, and none it could not keep read-only.
func TestQuestion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755)
	profile := "dns: {corp: 10.0.0.53}\nservices:\n" +
		"  jira: {host: jira.example.corp, description: Jira, dns: corp, secret: jira, env: JIRA_TOKEN, headers: [Authorization], modes: [box, task]}\n" +
		"  legacy: {host: legacy.example.corp, port: 8443, description: Old, dns: corp, modes: [box]}\n"
	os.WriteFile(config.ProfilePath(), []byte(profile), 0o644)
	project := t.TempDir()
	t.Chdir(project)
	msbLog := fakeMsb(t, "")
	seen := preparedSessions(t)

	if err := run([]string{"ask", "--agent", "claude", "--fresh", "что", "в тикете X-1?"}); err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 1 || (*seen)[0].Mode != "ask" || (*seen)[0].Prompt != "что в тикете X-1?" {
		t.Fatalf("сессия: %+v", *seen)
	}
	var line string
	for _, l := range readLines(t, msbLog) {
		if strings.HasPrefix(l, "run ") {
			line = l
		}
	}
	for _, want := range []string{"--proxy http://127.0.0.1:", "BOX_READ_ONLY=1", "jira.example.corp", "box-progress claude -p что в тикете X-1? --dangerously-skip-permissions --output-format stream-json --verbose"} {
		if !strings.Contains(line, want) {
			t.Errorf("нет %q в %s", want, line)
		}
	}
	if strings.Contains(line, "legacy.example.corp") {
		t.Errorf("сервис не на 443 не удержать на чтении, а он в сессии: %s", line)
	}

	*seen = nil
	for _, c := range []struct {
		args []string
		mode string
	}{
		{[]string{"ask", "--agent", "claude", "почему"}, "ask"},
		{[]string{"ask", "--agent", "claude", "-C", project, "почему"}, "ask"},
		{[]string{"ask", "почему", "-C", project, "--agent", "claude"}, "ask"},
		{[]string{"--untrusted", "--agent", "claude"}, "untrusted"},
		{[]string{"--agent", "claude", "-C", project}, "box"},
		{[]string{"--agent", "claude", "--port", "8080", project}, "box"},
		{[]string{project, "--agent", "claude", "--port", "8080"}, "box"},
	} {
		*seen = nil
		args := append([]string{"--fresh"}, c.args...)
		if c.args[0] == "ask" {
			args = append([]string{"ask", "--fresh"}, c.args[1:]...)
		}
		if err := run(args); err != nil {
			t.Errorf("%v: %v", c.args, err)
			continue
		}
		if len(*seen) != 1 || (*seen)[0].Mode != c.mode {
			t.Errorf("%v: %+v, ждали режим %s", c.args, *seen, c.mode)
		}
	}
	for args, want := range map[string]string{
		"-C|" + project + "|.":      "дважды",
		"слово":                     "не команда box и не папка",
		"как дела?":                 "box ask",
		"ask":                       "использование: box ask",
		"ask|как дела?|--|--model":  "аргументы после --",
		"ask|--untrusted|как дела?": "--untrusted",
		"--untrusted|что делает этот код": "не команда box и не папка",
	} {
		err := run(strings.Split(args, "|"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, ждали %q", args, err, want)
		}
	}
}

// A question in the background (box ask -d "вопрос") is box ask run by its own
// box process: the one-shot task_command and the rules proxy that keeps the
// services read-only.
func TestDetachedQuestion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	work := t.TempDir()
	t.Chdir(work)
	if err := os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755); err != nil {
		t.Fatal(err)
	}
	profile := "dns: {corp: 10.0.0.53}\nservices:\n  jira: {kind: jira, host: jira.example.corp, description: Jira, dns: corp, secret: jira, env: JIRA_TOKEN, headers: [Authorization], modes: [box, task]}\n"
	os.WriteFile(config.ProfilePath(), []byte(profile), 0o644)
	writeProfile(t, "work.yaml", "path: "+work+"\nresources: {cpus: 6, memory: 10G}\n")
	msbLog := fakeMsb(t, "")
	started := fakeSelf(t, 1)
	seen := preparedSessions(t)

	if err := run([]string{"ask", "-d", "--agent", "claude", "--cpus", "7", "что просят в SHOP-1?"}); err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 0 {
		t.Fatalf("prepareSession вызван в родителе для фоновой сессии: %+v", *seen)
	}
	b := started()[0]
	wantDir, _ := filepath.Abs(work)
	if s := b.Session; s.Mode != "ask" || !s.Detach || !b.History || s.Workdir != wantDir || s.CPUs != 7 || s.Memory != "10G" {
		t.Fatalf("сессия в фоне: %+v (want dir %s)", b, wantDir)
	}
	// Child runs from a different cwd and still uses the resolved workdir and resources.
	t.Chdir(t.TempDir())
	runBackground(t, b)
	if len(*seen) != 1 {
		t.Fatalf("prepareSession должен вызваться ровно один раз в дочернем процессе: %d", len(*seen))
	}
	var runs []string
	for _, l := range readLines(t, msbLog) {
		if strings.HasPrefix(l, "run ") {
			runs = append(runs, l)
		}
	}
	if len(runs) != 1 || strings.Contains(runs[0], " -d ") || !strings.Contains(runs[0], "--proxy http://127.0.0.1:") ||
		!strings.Contains(runs[0], "-c 7 -m 10G") ||
		!strings.HasSuffix(runs[0], `sh -c exec "$@" </dev/null sh box-progress claude -p что просят в SHOP-1? --dangerously-skip-permissions --output-format stream-json --verbose`) {
		t.Fatalf("msb run: %q", runs)
	}
	events, err := readJournal(journalPath())
	if err != nil {
		t.Fatal(err)
	}
	if last := events[len(events)-1]; last.Event != eventEnd || last.Outcome != answerReady {
		t.Errorf("конец вопроса в журнале: %+v", last)
	}
	for _, args := range [][]string{{"-d"}, {"-d", "--port", "8080", "что тут?"}} {
		if err := run(args); err == nil {
			t.Errorf("box %s: нет ошибки", strings.Join(args, " "))
		}
	}
}

// A background session holds a lock on its log while it lives: box logs -f
// stops when it ends, and targeted cleanup waits until the writer has finished.
func TestSessionLogLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(sessionLogDir(), 0o700)
	path := sessionLogPath("box-ask-000000-0001")
	os.WriteFile(path, []byte("ответ\n"), 0o600)
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	reader, _ := os.Open(path)
	defer reader.Close()
	if !sessionAlive(reader) {
		t.Error("сессия держит лог, а считается завершённой")
	}
	fakeMsb(t, "")
	if err := cleanSession("box-ask-000000-0001"); err == nil {
		t.Fatal("removed a locked log")
	}
	done := make(chan string)
	go func() {
		var out bytes.Buffer
		_ = copyLog(&out, reader, true)
		done <- out.String()
	}()
	time.Sleep(50 * time.Millisecond)
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	f.WriteString("ещё строка\n")
	f.Close()
	held.Close() // the session ended
	select {
	case got := <-done:
		if got != "ответ\nещё строка\n" {
			t.Errorf("лог: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("box logs -f не закончился вместе с сессией")
	}
	if err := cleanSession("box-ask-000000-0001"); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundPreparationFailureVisibleWithoutRuntime(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fakeMsb(t, "")
	work := t.TempDir()
	t.Chdir(work)
	get := fakeSelf(t, 1)
	preparedSessions(t)
	if err := run([]string{"ask", "-d", "--agent", "claude", "question"}); err != nil {
		t.Fatal(err)
	}
	b := get()[0]
	prepareSession = func(*config.Config, *sandbox.Session) (sandbox.Secrets, error) {
		return nil, errors.New("resolver offline")
	}
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err = backgroundChild(bytes.NewReader(data)); err == nil {
		t.Fatal("expected preparation failure")
	}
	events, err := readJournal(journalPath())
	if err != nil || len(events) != 2 || events[1].Error != "resolver offline" {
		t.Fatalf("%+v %v", events, err)
	}
	t.Setenv("FAKE_MSB_LS_FAIL", "1")
	out := captureStdout(t, func() error {
		if err := ps(nil); err == nil {
			t.Fatal("expected unavailable runtime error")
		}
		return nil
	})
	if !strings.Contains(out, b.Session.Name) || !strings.Contains(out, taskFailed) {
		t.Fatal(out)
	}
}
