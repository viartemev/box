package sandbox

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"box/internal/config"
)

// RepoLabel is the msb label with the GitLab project of a task sandbox: box ps
// and the task watcher read it back (msb inspect).
const RepoLabel = "box-repo"

var (
	// GitLab project paths: group/subgroup/project. Anything else (spaces,
	// options, URL syntax) has no business in a git URL or an msb label.
	repoPath = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*(/[A-Za-z0-9_.][A-Za-z0-9_.-]*)+$`)
	jiraKey  = regexp.MustCompile(`^[A-Z][A-Z0-9_]*-[1-9][0-9]*$`)
)

// CheckRepo refuses what is not a GitLab project path.
func CheckRepo(repo string) error {
	if !repoPath.MatchString(repo) || strings.Contains(repo, "..") {
		return fmt.Errorf("--repo: нужен путь проекта GitLab вида group/project, получено %q", repo)
	}
	return nil
}

// CheckJiraKey refuses what is not a Jira issue key (PROJ-123).
func CheckJiraKey(key string) error {
	if !jiraKey.MatchString(key) {
		return fmt.Errorf("--jira: нужен ключ задачи Jira вида PROJ-123, получено %q", key)
	}
	return nil
}

// CheckBranch asks git whether name is a valid branch name. A leading "-"
// passes check-ref-format but would be an option to git switch and git push.
func CheckBranch(name string) error {
	if name == "" || strings.HasPrefix(name, "-") {
		return fmt.Errorf("--branch: недопустимое имя ветки %q", name)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return errors.New("--branch: для проверки имени ветки нужен git на хосте")
	}
	if err := exec.Command(git, "check-ref-format", "refs/heads/"+name).Run(); err != nil {
		return fmt.Errorf("--branch: недопустимое имя ветки %q (git check-ref-format)", name)
	}
	return nil
}

// MinTimeout is the shortest --timeout: less leaves the agent no time after the clone.
const MinTimeout = 2 * time.Minute

// AgentTimeout is the agent's share of a task's time limit. msb kills the VM at
// the limit without a signal to anything inside it (checked with msb 0.7.14),
// so box-task stops the agent earlier and keeps the rest to commit and push.
func AgentTimeout(total time.Duration) time.Duration {
	return total - min(5*time.Minute, total/4)
}

// JiraService returns the session's service of kind jira, if the session has
// one. The same list as Build's: a project profile may be what adds Jira.
func JiraService(cfg *config.Config, s Session) (string, bool) {
	names, err := SessionServices(cfg, s)
	if err != nil {
		return "", false
	}
	for _, name := range cfg.ServicesOfKind("jira") {
		if slices.Contains(names, name) {
			return name, true
		}
	}
	return "", false
}

// CheckTaskOptions checks what a task session asks for, without the config:
// the repo, the task source and the options.
func CheckTaskOptions(s Session) error {
	if err := CheckRepo(s.Repo); err != nil {
		return err
	}
	if s.Prompt == "" && s.Issue == 0 && s.Jira == "" && s.MR == 0 {
		return errors.New("task: нет задачи — текст, --file, --issue, --jira или --mr")
	}
	sources := 0
	for _, set := range []bool{s.Issue != 0, s.Jira != "", s.MR != 0} {
		if set {
			sources++
		}
	}
	if sources > 1 {
		return errors.New("task: --issue, --jira и --mr — что-то одно")
	}
	if s.Issue < 0 || s.MR < 0 {
		return errors.New("task: номер issue или MR — целое число больше 0")
	}
	if s.Jira != "" {
		if err := CheckJiraKey(s.Jira); err != nil {
			return err
		}
	}
	if s.Branch != "" {
		if s.MR != 0 {
			return errors.New("--branch не нужен с --mr: агент пушит в ветку MR")
		}
		if err := CheckBranch(s.Branch); err != nil {
			return err
		}
	}
	if s.Timeout != 0 && s.Timeout < MinTimeout {
		return fmt.Errorf("--timeout: не меньше %s", MinTimeout)
	}
	return nil
}

// CheckTask checks a task session before anything starts: box task checks it
// before it prepares the session, Build again before the VM.
func CheckTask(cfg *config.Config, s Session) error {
	if err := CheckTaskOptions(s); err != nil {
		return err
	}
	if s.Jira != "" {
		if _, ok := JiraService(cfg, s); !ok {
			return errors.New("--jira: в режиме task нет сервиса Jira (сервис с kind: jira в services и в modes.task.services)")
		}
	}
	if len(cfg.Agents[s.Agent].TaskCommand) == 0 {
		return fmt.Errorf("у агента %s нет task_command", s.Agent)
	}
	return cfg.Task.CheckTarget()
}

// taskArgs are the msb flags of a task: what box-task reads (see the comment at
// its top) and the time limit.
func taskArgs(cfg *config.Config, s Session) []string {
	env := []string{
		"BOX_REPO=" + s.Repo,
		"BOX_FORK_NAMESPACE=" + cfg.Task.ForkNamespace,
	}
	if s.Prompt != "" {
		env = append(env, "BOX_PROMPT="+s.Prompt)
	}
	if cfg.Task.PushToProject {
		env = append(env, "BOX_PUSH_TO_PROJECT=1")
	}
	if s.Issue != 0 {
		env = append(env, "BOX_ISSUE="+strconv.Itoa(s.Issue))
	}
	if s.MR != 0 {
		env = append(env, "BOX_MR="+strconv.Itoa(s.MR))
	}
	if s.Branch != "" {
		env = append(env, "BOX_BRANCH="+s.Branch)
	}
	if name, ok := JiraService(cfg, s); ok && s.Jira != "" {
		svc := cfg.Services[name]
		env = append(env, "BOX_JIRA="+s.Jira, "BOX_JIRA_HOST="+svc.Host)
		// The variable with the placeholder and how to send it: the header, the
		// word before the token, and the login for Basic (box-task then sends
		// base64(user:placeholder)). msb puts the token in on the way out, inside
		// Basic too.
		if header, scheme := svc.AuthHeader(); svc.Secret != "" && header != "" {
			env = append(env, "BOX_JIRA_ENV="+svc.Env, "BOX_JIRA_HEADER="+header)
			if svc.User != "" {
				env = append(env, "BOX_JIRA_USER="+svc.User)
			} else if scheme != "" {
				env = append(env, "BOX_JIRA_SCHEME="+scheme)
			}
		}
	}
	var args []string
	if s.Timeout > 0 {
		env = append(env, fmt.Sprintf("BOX_AGENT_TIMEOUT=%d", int(AgentTimeout(s.Timeout).Seconds())))
		// --max-duration, not --timeout: msb applies --timeout only to a command
		// it waits for, and box task -d does not wait (checked with msb 0.7.14).
		args = append(args, "--max-duration", fmt.Sprintf("%ds", int(s.Timeout.Seconds())))
	}
	args = append(args, "--label", RepoLabel+"="+s.Repo)
	for _, e := range env {
		args = append(args, "-e", e)
	}
	return args
}
