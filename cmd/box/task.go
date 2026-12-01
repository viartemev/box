package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"box/internal/config"
	"box/internal/sandbox"
)

// taskOptions are the flags of box task on top of the common ones.
type taskOptions struct {
	repos   []string
	file    string
	issue   int
	jira    string
	mr      int
	branch  string
	timeout time.Duration
}

// taskFlagNames are the flags that make sense only in box task.
var taskFlagNames = []string{"repo", "file", "issue", "jira", "mr", "branch", "timeout"}

func (o *taskOptions) register(fs *flag.FlagSet) {
	fs.Func("repo", "проект GitLab для task (group/project); несколько раз — несколько задач в фоне", func(v string) error {
		o.repos = append(o.repos, v)
		return nil
	})
	fs.StringVar(&o.file, "file", "", "task: текст задачи из файла (- — из stdin)")
	fs.IntVar(&o.issue, "issue", 0, "task: задача из issue GitLab этого репо")
	fs.StringVar(&o.jira, "jira", "", "task: задача из Jira (ключ PROJ-123)")
	fs.IntVar(&o.mr, "mr", 0, "task: доработать ветку открытого MR этого репо")
	fs.StringVar(&o.branch, "branch", "", "task: имя ветки вместо agent/<время>")
	fs.DurationVar(&o.timeout, "timeout", 0, "task: предел времени задачи, например 30m")
}

// repoOfFolder finds the GitLab project of a folder for box task without
// --repo: the first git remote (origin first) on the host of the kind: gitlab
// service. It reads the folder's git config only: git runs no hooks and no
// fsmonitor for that.
func repoOfFolder(cfg *config.Config, dir string) (string, error) {
	var host string
	if g := cfg.ServicesOfKind("gitlab"); len(g) > 0 {
		host = cfg.Services[g[0]].Host
	}
	if host == "" {
		return "", errors.New("task: нужен --repo group/project (в конфиге нет GitLab: box setup)")
	}
	// --local: outside a repository git fails (128) instead of reading the global config.
	out, err := exec.Command("git", "-C", dir, "config", "--local", "--get-regexp", `^remote\..*\.url$`).Output()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1: no remote at all
		return "", fmt.Errorf("task: нужен --repo group/project — %s не git-репозиторий", dir)
	}
	var repos []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		key, u, _ := strings.Cut(line, " ")
		if p := gitlabPath(u, host); p != "" {
			if key == "remote.origin.url" {
				repos = append([]string{p}, repos...)
			} else {
				repos = append(repos, p)
			}
		}
	}
	if len(repos) == 0 {
		return "", fmt.Errorf("task: нужен --repo group/project — у %s нет remote на %s", dir, host)
	}
	return repos[0], nil
}

// gitlabPath returns group/project of a git remote URL on host, "" for
// another host: https://host/g/p.git, git@host:g/p.git, ssh://git@host:2222/g/p.
func gitlabPath(remote, host string) string {
	var h, p string
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		h, p = u.Hostname(), u.Path
	} else if at, rest, ok := strings.Cut(remote, ":"); ok && !strings.Contains(at, "/") {
		_, h, _ = strings.Cut(at, "@")
		if h == "" {
			h = at
		}
		p = rest
	}
	if !strings.EqualFold(h, host) {
		return ""
	}
	p = strings.TrimSuffix(strings.Trim(p, "/"), ".git")
	if !strings.Contains(p, "/") {
		return ""
	}
	return p
}

// maxTaskFile caps --file: the text travels to the VM in a variable on msb's
// command line, and box-task hands it to the agent as one argument with the
// issue or review text added. Linux takes at most 128 KiB in one exec string.
const maxTaskFile = 64 << 10

// taskSessions turns the command line of box task into one session per --repo.
// set holds the flags given explicitly; text is the task from the arguments.
// The host never reads the issue, the Jira task or the MR: it has no token for
// them, box-task does it in the VM with the placeholder.
func taskSessions(base sandbox.Session, o taskOptions, text []string, detach bool, set map[string]bool, stdin io.Reader) ([]sandbox.Session, error) {
	if len(o.repos) == 0 {
		return nil, errors.New("task: нужен --repo group/project")
	}
	for i, r := range o.repos {
		if slices.Contains(o.repos[:i], r) {
			return nil, fmt.Errorf("--repo %s указан дважды", r)
		}
	}
	if len(o.repos) > 1 && !detach {
		return nil, errors.New("несколько --repo — это несколько задач в фоне: добавьте -d")
	}
	// 0 means "not given" in Session: an explicit --issue 0 must not vanish.
	if (set["issue"] && o.issue <= 0) || (set["mr"] && o.mr <= 0) {
		return nil, errors.New("--issue и --mr — номер больше 0")
	}
	if set["jira"] && o.jira == "" {
		return nil, errors.New("--jira: нужен ключ задачи вида PROJ-123")
	}
	if set["branch"] && o.branch == "" {
		return nil, errors.New("--branch: пустое имя ветки")
	}
	if set["timeout"] && o.timeout <= 0 {
		return nil, errors.New("--timeout: нужна длительность больше 0, например 30m")
	}
	if len(o.repos) > 1 && (set["issue"] || set["mr"]) {
		return nil, errors.New("номер issue или MR — из одного репо: с --issue и --mr укажите один --repo")
	}
	prompt := strings.TrimSpace(strings.Join(text, " "))
	if set["file"] {
		if prompt != "" {
			return nil, errors.New("текст задачи — либо в аргументах, либо в --file")
		}
		var err error
		if prompt, err = readTaskFile(o.file, stdin); err != nil {
			return nil, err
		}
	}
	var out []sandbox.Session
	for _, r := range o.repos {
		s := base
		s.Repo, s.Prompt, s.Detach = r, prompt, detach
		s.Issue, s.Jira, s.MR, s.Branch, s.Timeout = o.issue, o.jira, o.mr, o.branch, o.timeout
		if err := sandbox.CheckTaskOptions(s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// readTaskFile reads the task text from a file, or from stdin for "-".
func readTaskFile(path string, stdin io.Reader) (string, error) {
	r := stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("--file: %w", err)
		}
		defer f.Close()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, maxTaskFile+1))
	if err != nil {
		return "", fmt.Errorf("--file: %w", err)
	}
	if len(data) > maxTaskFile {
		return "", fmt.Errorf("--file: задача больше %d КБ", maxTaskFile>>10)
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "", errors.New("--file: пустая задача")
	}
	return text, nil
}

// selfExecutable is the box binary for the processes it starts (a session in
// the background, the rules proxy of bb machines). Tests point it at a stub:
// the test binary itself would run every test again.
var selfExecutable = os.Executable

// taskResult is what box knows about a task sandbox: its project, whether it
// still runs and, from the end of its log, the outcome and the MR.
type taskResult struct {
	Name, Repo, State, MR string
}

var (
	mrMarker    = regexp.MustCompile(`(?m)^box: MR: (https://[A-Za-z0-9.-]+(?::[0-9]+)?/[A-Za-z0-9_.~/-]+/-/merge_requests/[0-9]+)\s*$`)
	cloneMarker = regexp.MustCompile(`(?m)^box: клонирую (\S+)\s*$`)
	// Whole lines only: an agent reading box-task prints its echo lines too.
	partialMarker   = regexp.MustCompile(`(?m)^box: агент завершился с кодом [0-9]+ `)
	noChangesMarker = regexp.MustCompile(`(?m)^box: агент ничего не изменил`)
)

// Outcomes of a task, as box ps and the notification show them.
const (
	taskRunning   = "работает"
	taskDone      = "готово"
	taskPartial   = "не завершено"
	taskNoChanges = "без изменений"
	taskFailed    = "ошибка"
)

// taskState reads the outcome from the end of a stopped task's log: the lines
// that box-task prints. The agent writes to the same log and could print them
// too, so this is for display only; the MR link must point to the GitLab host.
func taskState(log, gitlabHost string) (state, mr string) {
	for _, m := range mrMarker.FindAllStringSubmatch(log, -1) {
		if u, err := url.Parse(m[1]); err == nil && (gitlabHost == "" || u.Host == gitlabHost) {
			mr = m[1]
		}
	}
	switch {
	case mr != "" && partialMarker.MatchString(log):
		return taskPartial, mr
	case mr != "":
		return taskDone, mr
	case noChangesMarker.MatchString(log):
		return taskNoChanges, ""
	}
	return taskFailed, ""
}

// inspectTask collects what box ps shows about a task sandbox.
func inspectTask(msb, name string, running bool, gitlabHost string) taskResult {
	r := taskResult{Name: name, State: taskRunning}
	if out, err := exec.Command(msb, "inspect", "--format", "json", name).Output(); err == nil {
		r.Repo = repoLabel(out)
	}
	log := sessionLogTail(msb, name)
	if r.Repo == "" { // sandboxes started before the label
		if m := cloneMarker.FindStringSubmatch(log); m != nil {
			r.Repo = m[1]
		}
	}
	if !running {
		r.State, r.MR = taskState(log, gitlabHost)
	} else if _, mr := taskState(log, gitlabHost); mr != "" {
		r.MR = mr // box-task is past the MR, the sandbox is about to stop
	}
	return r
}

// repoLabel takes the project from `msb inspect --format json`.
func repoLabel(inspect []byte) string {
	var v struct {
		Config struct {
			Labels map[string]string `json:"labels"`
		} `json:"config"`
	}
	if json.Unmarshal(inspect, &v) != nil {
		return ""
	}
	return v.Config.Labels[sandbox.RepoLabel]
}

func gitlabHost(cfg *config.Config) string {
	for _, name := range cfg.ServicesOfKind("gitlab") {
		return cfg.Services[name].Host
	}
	return ""
}

func isTaskSandbox(name string) bool { return strings.HasPrefix(name, "box-task-") }

// sandboxStatuses maps sandbox names to their msb status (msb ls --format json).
func sandboxStatuses(msb string) (map[string]string, error) {
	out, err := exec.Command(msb, "ls", "--format", "json").Output()
	if err != nil {
		return nil, err
	}
	return parseStatuses(out)
}

func parseStatuses(data []byte) (map[string]string, error) {
	var list []struct{ Name, Status string }
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("msb ls: %w", err)
	}
	m := map[string]string{}
	for _, e := range list {
		m[e.Name] = e.Status
	}
	return m, nil
}

// sessionSandboxes splits the session sandboxes (box-*, bb machines aside)
// into those that ended and those that have not, by msb's status. It is the
// one liveness check of box: `msb ls --running` leaves a booting VM out, and
// box clean and box shell took it for a stopped one. An error
// is returned as is: a destructive command must not guess.
func sessionSandboxes() (ended, active []string, err error) {
	msb, err := sandbox.Msb()
	if err != nil {
		return nil, nil, err
	}
	st, err := sandboxStatuses(msb)
	if err != nil {
		return nil, nil, fmt.Errorf("не удалось узнать состояние песочниц: %w", err)
	}
	active = activeSandboxes(st, sandbox.IsSession)
	for _, name := range slices.Sorted(maps.Keys(st)) {
		if sandbox.IsSession(name) && !activeStatus(st[name]) {
			ended = append(ended, name)
		}
	}
	return ended, active, nil
}

// activeSandboxes are the sandboxes of statuses that have not ended, by name.
func activeSandboxes(statuses map[string]string, include func(string) bool) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(statuses)) {
		if include(name) && activeStatus(statuses[name]) {
			out = append(out, name)
		}
	}
	return out
}

// activeStatus reports a sandbox that has not ended yet. A booting VM is
// "Starting" for a while and is not in `msb ls --running`: a watcher checking
// only that list reported the task as ended right after it started.
// Stopped, Crashed, an unknown status or no sandbox at all mean it is over.
func activeStatus(status string) bool {
	switch status {
	case "Created", "Starting", "Running", "Draining", "Stopping", "Paused":
		return true
	}
	return false
}

// psLine is one line of box ps.
func psLine(name string, task *taskResult) string {
	if task == nil {
		return fmt.Sprintf("%-34s завершена (лог: box logs %s, убрать: box clean)", name, name)
	}
	line := fmt.Sprintf("%-34s %-14s %s", name, task.State, task.Repo)
	if task.MR != "" {
		line += "  " + task.MR
	}
	return strings.TrimRight(line, " ")
}

// answerReady is the outcome of a question in the background.
const answerReady = "ответ готов"

// notifyAnswer tells the user that a question in the background ended. The
// notification has neither the question nor the answer: only where to read it.
func notifyAnswer(r taskResult) {
	fmt.Printf("%s %s: %s\n", time.Now().Format(time.RFC3339), r.Name, r.State)
	text := r.State
	if r.State == answerReady {
		text += ": box logs " + r.Name
	}
	if err := desktopNotify("box: вопрос", text); err != nil {
		fmt.Println("уведомление:", err)
	}
}

// notifyTask tells the user that a background task ended: a desktop
// notification and, if configured, a message to task.notify_webhook. Neither
// gets the task text: only the repo, the outcome and the MR link.
func notifyTask(cfg *config.Config, r taskResult) {
	fmt.Printf("%s %s: %s %s %s\n", time.Now().Format(time.RFC3339), r.Name, r.State, r.Repo, r.MR)
	text := r.State
	if r.MR != "" {
		text += ": " + r.MR
	} else {
		text += " (box logs " + r.Name + ")"
	}
	if err := desktopNotify("box: "+r.Repo, text); err != nil {
		fmt.Println("уведомление:", err)
	}
	if cfg.Task.NotifyWebhook != "" {
		if err := postWebhook(&http.Client{Timeout: 15 * time.Second}, cfg.Task.NotifyWebhook, r); err != nil {
			fmt.Println("task.notify_webhook:", err)
		}
	}
}

// notifier is the command that shows a desktop notification with a title and
// a text, nil when there is none: osascript on macOS, notify-send on Linux if
// it is installed. Title and text go as arguments, never inside a script: the
// MR link comes from the VM's log.
func notifier(goos string, lookPath func(string) (string, error)) func(title, text string) *exec.Cmd {
	switch goos {
	case "darwin":
		return func(title, text string) *exec.Cmd {
			return exec.Command("osascript",
				"-e", "on run argv",
				"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
				"-e", "end run",
				title, text)
		}
	case "linux":
		bin, err := lookPath("notify-send")
		if err != nil {
			return nil
		}
		return func(title, text string) *exec.Cmd {
			// "--": a title starting with "-" must not be taken for an option.
			return exec.Command(bin, "--app-name=box", "--", title, text)
		}
	}
	return nil
}

func desktopNotify(title, text string) error {
	if n := notifier(runtime.GOOS, exec.LookPath); n != nil {
		return n(title, text).Run()
	}
	return nil
}

// canNotify reports whether the end of a background task will reach the
// user: box only promises a notification it can deliver.
func canNotify(cfg *config.Config) bool {
	return notifier(runtime.GOOS, exec.LookPath) != nil || cfg.Task.NotifyWebhook != ""
}

// postWebhook sends the outcome to an incoming webhook (Mattermost and Slack
// both take {"text": …}).
func postWebhook(client *http.Client, hook string, r taskResult) error {
	if u, err := url.Parse(hook); err != nil || u.Scheme != "https" {
		return errors.New("нужен адрес https://…")
	}
	text := fmt.Sprintf("box: задача в %s — %s", r.Repo, r.State)
	if r.MR != "" {
		text += ": " + r.MR
	}
	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	resp, err := client.Post(hook, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("ответ %s", resp.Status)
	}
	return nil
}
