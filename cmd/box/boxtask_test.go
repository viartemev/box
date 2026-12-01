package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fakeGlab answers what box-task asks GitLab in these tests and logs every call.
// The fork agents/g-p of g/p exists; MR !5 comes from its branch feature.
const fakeGlab = `#!/bin/sh
printf '%s\n' "$*" >> "$GLAB_LOG"
case "$*" in
"api projects/agents%2Fg-p") echo '{"forked_from_project":{"path_with_namespace":"g/p"}}' ;;
"api projects/g%2Fp/merge_requests/5") echo '{"state":"opened","source_project_id":2,"target_project_id":1,"source_branch":"feature","web_url":"https://gitlab.test/g/p/-/merge_requests/5"}' ;;
"api projects/2") echo '{"path_with_namespace":"agents/g-p","forked_from_project":{"id":1}}' ;;
"mr create "*) echo "https://gitlab.test/g/p/-/merge_requests/7" ;;
*discussions*|*pipelines*) echo '[]' ;;
*/notes*) echo '{}' ;;
*) echo "fake glab: $*" >&2; exit 1 ;;
esac
`

// taskRepos is a GitLab of bare repositories: git reaches https://gitlab.test/
// through url.insteadOf. g/p has a commit on main, its fork agents/g-p has
// the same history plus the branch feature (of MR !5).
type taskRepos struct {
	dir, origin, fork string
	env               []string
}

func newTaskRepos(t *testing.T) *taskRepos {
	t.Helper()
	dir := t.TempDir()
	r := &taskRepos{dir: dir, origin: filepath.Join(dir, "remotes", "g", "p.git"), fork: filepath.Join(dir, "remotes", "agents", "g-p.git")}
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(fakeGlab), 0o755); err != nil {
		t.Fatal(err)
	}
	gitconfig := filepath.Join(dir, "gitconfig")
	os.WriteFile(gitconfig, []byte("[user]\n\tname = agent\n\temail = agent@example.com\n[init]\n\tdefaultBranch = main\n"+
		"[url \"file://"+filepath.Join(dir, "remotes")+"/\"]\n\tinsteadOf = https://gitlab.test/\n"), 0o644)
	lib, _ := filepath.Abs("../../images/base/box-task-lib.sh")
	home := filepath.Join(dir, "home")
	os.MkdirAll(home, 0o755)
	r.env = vmEnv(home,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL="+gitconfig, "GIT_CONFIG_NOSYSTEM=1",
		"GLAB_LOG="+filepath.Join(dir, "glab.log"),
		"BOX_TASK_LIB="+lib, "BOX_TASK_WORK="+filepath.Join(dir, "work"),
		"BOX_REPO=g/p", "BOX_GITLAB_HOST=gitlab.test", "BOX_FORK_NAMESPACE=agents", "BOX_AGENT=test")

	seed := filepath.Join(dir, "seed")
	r.git(t, "", "init", "-q", seed)
	os.WriteFile(filepath.Join(seed, "a.txt"), []byte("original\n"), 0o644)
	r.git(t, seed, "add", "-A")
	r.git(t, seed, "commit", "-qm", "init")
	r.git(t, "", "clone", "-q", "--bare", seed, r.origin)
	r.git(t, "", "clone", "-q", "--bare", r.origin, r.fork)
	r.git(t, seed, "switch", "-qc", "feature")
	os.WriteFile(filepath.Join(seed, "f.txt"), []byte("feature\n"), 0o644)
	r.git(t, seed, "add", "-A")
	r.git(t, seed, "commit", "-qm", "feature")
	r.git(t, seed, "push", "-q", r.fork, "feature")
	return r
}

func (r *taskRepos) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// run sources box-task (it then only declares functions) and starts main the
// way the script does it itself. agent is the agent: a shell script run in the clone.
func (r *taskRepos) run(t *testing.T, bash, agent string, env ...string) (code int, out string) {
	t.Helper()
	os.RemoveAll(filepath.Join(r.dir, "work")) // a new VM each time
	script, _ := filepath.Abs("../../images/base/box-task")
	cmd := exec.Command(bash, "-c", `. "$1"; shift; trap on_exit EXIT; main "$@"`, "test", script, "sh", "-c", agent)
	cmd.Env = append(append([]string{}, r.env...), env...)
	cmd.Dir = r.dir
	b, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), string(b)
	} else if err != nil {
		t.Fatal(err)
	}
	return 0, string(b)
}

func (r *taskRepos) glabLog(t *testing.T) string {
	data, _ := os.ReadFile(filepath.Join(r.dir, "glab.log"))
	return string(data)
}

// fileAt is the file on a branch of a bare repository, "" if it is not there.
func fileAt(repo, branch, file string) string {
	out, err := exec.Command("git", "--git-dir", repo, "show", branch+":"+file).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// needBash finds bash 4.4+ (box-task uses inherit_errexit); macOS has 3.2 in /bin.
func needBash(t *testing.T) string {
	t.Helper()
	needTools(t, "jq", "git", "bash")
	bash, _ := exec.LookPath("bash")
	out, err := exec.Command(bash, "-c", `echo $((BASH_VERSINFO[0]*100+BASH_VERSINFO[1]))`).Output()
	if v, _ := strconv.Atoi(strings.TrimSpace(string(out))); err != nil || v < 404 {
		if os.Getenv("CI") != "" {
			t.Fatalf("bash %s: нужен 4.4+", out)
		}
		t.Skip("нужен bash 4.4+")
	}
	return bash
}

func TestBoxTaskOpensMR(t *testing.T) {
	bash := needBash(t)
	r := newTaskRepos(t)
	// The agent leaves hooks that would fail box-task's own commit and push.
	code, out := r.run(t, bash, `echo changed > a.txt
		mkdir -p .hooks && printf '#!/bin/sh\nexit 1\n' > .hooks/pre-commit && cp .hooks/pre-commit .hooks/pre-push
		chmod +x .hooks/* && git config core.hooksPath .hooks`,
		"BOX_PROMPT=поправь a.txt")
	if code != 0 {
		t.Fatalf("код %d:\n%s", code, out)
	}
	branch := r.git(t, "", "--git-dir", r.fork, "for-each-ref", "--format=%(refname:short)", "refs/heads/agent/")
	if !strings.HasPrefix(branch, "agent/") || fileAt(r.fork, branch, "a.txt") != "changed" {
		t.Fatalf("ветка в форке %q:\n%s", branch, out)
	}
	if fileAt(r.origin, branch, "a.txt") != "" {
		t.Error("push в сам проект, а не в форк")
	}
	log := r.glabLog(t)
	for _, want := range []string{"mr create --draft --yes --head agents/g-p --source-branch " + branch + " --target-branch main --title Draft: поправь a.txt"} {
		if !strings.Contains(log, want) {
			t.Errorf("нет %q в вызовах glab:\n%s", want, log)
		}
	}
	if !strings.Contains(out, "box: MR: https://gitlab.test/g/p/-/merge_requests/7") {
		t.Errorf("нет маркера MR:\n%s", out)
	}
}

// The agent switched to its own branch and committed there: HEAD goes to the
// task's branch all the same.
func TestBoxTaskAgentSwitchedBranch(t *testing.T) {
	bash := needBash(t)
	r := newTaskRepos(t)
	code, out := r.run(t, bash, `git switch -qc mine && echo new > b.txt && git add b.txt && git commit -qm wip`,
		"BOX_PROMPT=b.txt", "BOX_BRANCH=agent/fix")
	if code != 0 {
		t.Fatalf("код %d:\n%s", code, out)
	}
	if fileAt(r.fork, "agent/fix", "b.txt") != "new" {
		t.Errorf("коммит агента не в agent/fix:\n%s", out)
	}
	if !strings.Contains(out, "агент переключился с agent/fix на mine") {
		t.Errorf("нет сообщения о смене ветки:\n%s", out)
	}
}

func TestBoxTaskNothingChanged(t *testing.T) {
	bash := needBash(t)
	r := newTaskRepos(t)
	code, out := r.run(t, bash, `true`, "BOX_PROMPT=ничего")
	if code != 0 || !strings.Contains(out, "box: агент ничего не изменил") {
		t.Fatalf("код %d:\n%s", code, out)
	}
	if strings.Contains(r.glabLog(t), "mr create") {
		t.Error("MR без изменений")
	}
}

// The agent failed after part of the work: it goes to a draft MR marked
// unfinished, and the code tells box that the sandbox is not needed.
func TestBoxTaskAgentFailedPartialMR(t *testing.T) {
	bash := needBash(t)
	r := newTaskRepos(t)
	code, out := r.run(t, bash, `echo half > a.txt; exit 5`, "BOX_PROMPT=половина", "BOX_BRANCH=agent/half")
	if code != taskPartialMR {
		t.Fatalf("код %d, ждали %d:\n%s", code, taskPartialMR, out)
	}
	if fileAt(r.fork, "agent/half", "a.txt") != "half" {
		t.Error("сделанное агентом не в форке")
	}
	if log := r.glabLog(t); !strings.Contains(log, "--title Draft: [не завершено] половина") {
		t.Errorf("MR без пометки:\n%s", log)
	}

	// The same code from an agent that changed nothing is not "MR created".
	code, out = newTaskRepos(t).run(t, bash, `exit 3`, "BOX_PROMPT=x")
	if code != 1 {
		t.Errorf("агент с кодом 3 без MR: код %d:\n%s", code, out)
	}
}

// --branch that is already in the fork: refused before the agent runs.
func TestBoxTaskBranchTaken(t *testing.T) {
	bash := needBash(t)
	r := newTaskRepos(t)
	marker := filepath.Join(r.dir, "agent-ran")
	code, out := r.run(t, bash, `touch `+marker, "BOX_PROMPT=x", "BOX_BRANCH=feature")
	if code != 1 || !strings.Contains(out, "ветка feature уже есть") {
		t.Errorf("код %d:\n%s", code, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("агент запущен, хотя ветка занята")
	}
}

// --mr: the agent's work goes to the MR's branch in the fork. If the agent
// failed after that, the code is the same as for a partial MR.
func TestBoxTaskUpdateMR(t *testing.T) {
	bash := needBash(t)
	r := newTaskRepos(t)
	code, out := r.run(t, bash, `echo fixed > f.txt`, "BOX_MR=5")
	if code != 0 || fileAt(r.fork, "feature", "f.txt") != "fixed" {
		t.Fatalf("код %d:\n%s", code, out)
	}
	if log := r.glabLog(t); !strings.Contains(log, "merge_requests/5/notes") || strings.Contains(log, "mr create") {
		t.Errorf("вызовы glab:\n%s", log)
	}

	code, out = r.run(t, bash, `echo again > f.txt; exit 4`, "BOX_MR=5")
	if code != taskPartialMR || fileAt(r.fork, "feature", "f.txt") != "again" {
		t.Errorf("агент упал после правок: код %d:\n%s", code, out)
	}

	code, out = r.run(t, bash, `exit 4`, "BOX_MR=5")
	if code != 4 {
		t.Errorf("агент упал без правок: код %d:\n%s", code, out)
	}
}

// --jira: the header box-task sends, with Bearer and with a Basic login. The
// placeholder must end up where msb looks for it: after the scheme or inside base64.
func TestBoxTaskJiraAuth(t *testing.T) {
	bash := needBash(t)
	dir := t.TempDir()
	// curl prints its Authorization header and answers like Jira.
	curl := "#!/bin/sh\nfor a; do case $a in Authorization:*) echo \"$a\" >&2;; esac; done\necho '{\"fields\":{\"summary\":\"Fixes #7 @all\"}}'\n"
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	lib, _ := filepath.Abs("../../images/base/box-task-lib.sh")
	for _, tc := range []struct {
		env  []string
		want string
	}{
		{[]string{"BOX_JIRA_HEADER=Authorization", "BOX_JIRA_SCHEME=Bearer"}, "Authorization: Bearer $MSB_JIRA_TOKEN"},
		{[]string{"BOX_JIRA_HEADER=Authorization", "BOX_JIRA_USER=robot"}, "Authorization: Basic cm9ib3Q6JE1TQl9KSVJBX1RPS0VO"}, // robot:$MSB_JIRA_TOKEN
	} {
		cmd := exec.Command(bash, "-c", `set -euo pipefail; . "$1"; task_jira; printf '%s\n' "$BOX_PROMPT"`, "test", lib)
		cmd.Env = vmEnv(dir, append([]string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"BOX_JIRA=SHOP-1", "BOX_JIRA_HOST=jira.test", "BOX_JIRA_ENV=JIRA_TOKEN", "JIRA_TOKEN=$MSB_JIRA_TOKEN"}, tc.env...)...)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), tc.want+"\n") {
			t.Errorf("%v: ждали %q: %v:\n%s", tc.env, tc.want, err, out)
		}
		// The title from Jira can neither mention people nor close issues from the commit.
		if !strings.Contains(string(out), "SHOP-1: Fixes ＃7 ＠all") {
			t.Errorf("заголовок не обезврежен:\n%s", out)
		}
	}
}

// A prompt that starts with "-" is its own argument of the agent's command:
// the agent's CLI would parse it as an option.
func TestBoxTaskPromptStartingWithDash(t *testing.T) {
	bash := needBash(t)
	lib, _ := filepath.Abs("../../images/base/box-task-lib.sh")
	for prompt, want := range map[string]string{
		"--dangerously-skip-permissions": "[Задача: --dangerously-skip-permissions]",
		"-p x":                           "[Задача: -p x]",
		"почини - и всё":                 "[почини - и всё]",
	} {
		cmd := exec.Command(bash, "-c", `set -euo pipefail; . "$1"; TASK_PROMPT=$2; task_run_agent printf '[%s]\n' '{prompt}'`, "test", lib, prompt)
		cmd.Env = vmEnv(t.TempDir())
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("%q: %v: %q, ждали %q", prompt, err, out, want)
		}
	}
}

// Changes inside a submodule show in git status but stage nothing: the commit
// of nothing used to stop box-task under set -e, before the push and the MR.
func TestBoxTaskDirtySubmodule(t *testing.T) {
	bash := needBash(t)
	const agent = `git init -q sub && (cd sub && echo x > f && git add f && git commit -qm s) &&
		git add sub 2>/dev/null && git commit -qm "add sub" && echo dirty >> sub/f`
	r := newTaskRepos(t)
	code, out := r.run(t, bash, agent, "BOX_PROMPT=сабмодуль", "BOX_BRANCH=agent/sub")
	if code != 0 || !strings.Contains(r.glabLog(t), "mr create") {
		t.Fatalf("код %d, вызовы glab:\n%s\n%s", code, r.glabLog(t), out)
	}
	if got := r.git(t, "", "--git-dir", r.fork, "log", "-1", "--format=%s", "agent/sub"); got != "add sub" {
		t.Errorf("в форке не коммит агента: %q:\n%s", got, out)
	}

	r = newTaskRepos(t)
	code, out = r.run(t, bash, agent, "BOX_MR=5")
	if code != 0 || !strings.Contains(r.glabLog(t), "merge_requests/5/notes") {
		t.Fatalf("--mr: код %d, вызовы glab:\n%s\n%s", code, r.glabLog(t), out)
	}
	if got := r.git(t, "", "--git-dir", r.fork, "log", "-1", "--format=%s", "feature"); got != "add sub" {
		t.Errorf("--mr: в форке не коммит агента: %q:\n%s", got, out)
	}
}

// The scripts the image runs are not executable in git: the build sets the
// mode itself, so a plain `docker build images/base` gives a working image.
func TestBaseImageScriptsExecutable(t *testing.T) {
	data, err := os.ReadFile("../../images/base/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"box-entry", "box-task", "git-credential-box"} {
		ok := false
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) > 2 && f[0] == "COPY" && f[1] == "--chmod=0755" && slices.Contains(f[2:len(f)-1], name) {
				ok = true
			}
		}
		if !ok {
			t.Errorf("%s: в Dockerfile нет COPY --chmod=0755", name)
		}
	}
}
