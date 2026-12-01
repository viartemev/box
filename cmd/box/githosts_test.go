package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// gitHostsEnv is the VM environment of a session with two git hosts: the GitLab
// and GitHub. jira has a token too, but is not a git host.
var gitHostsEnv = []string{
	`BOX_GIT_HOSTS=[{"host":"gitlab.example.com","env":"GITLAB_TOKEN","user":"oauth2"},{"host":"github.com","env":"GITHUB_TOKEN","user":"x-access-token"},{"host":"gitea.example.com","env":"GITEA_TOKEN","user":""}]`,
	"BOX_GITLAB_HOST=gitlab.example.com",
	"GITLAB_TOKEN=$MSB_GITLAB_TOKEN",
	"GITHUB_TOKEN=$MSB_GITHUB_TOKEN",
	"JIRA_TOKEN=$MSB_JIRA_TOKEN",
}

// vmEnv is the test's environment without anything the scripts read, plus env.
func vmEnv(home string, env ...string) []string {
	var out []string
	for _, e := range os.Environ() {
		name, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(name, "BOX_") || strings.HasPrefix(name, "GIT") || strings.HasSuffix(name, "_TOKEN") || name == "HOME" {
			continue
		}
		out = append(out, e)
	}
	return append(append(out, "HOME="+home), env...)
}

func needJQ(t *testing.T) {
	t.Helper()
	needTools(t, "jq", "git")
}

// needTools skips a test that runs the image's scripts when a tool they need
// is missing. In CI (CI is set) that is a failure instead: the job is meant to
// have them, and skipped hook tests would pass silently.
func needTools(t *testing.T, bins ...string) {
	t.Helper()
	for _, bin := range bins {
		if _, err := exec.LookPath(bin); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("нет %s: в CI тест не пропускается", bin)
			}
			t.Skip("нет " + bin)
		}
	}
}

// The credential helper hands each git host its own placeholder and nothing to
// any other host: a placeholder sent elsewhere is a violation of the mode.
func TestGitCredentialHelperPerHost(t *testing.T) {
	needJQ(t)
	ask := func(env []string, op, host string) string {
		t.Helper()
		cmd := exec.Command("sh", "../../images/base/git-credential-box", op)
		cmd.Env = vmEnv(t.TempDir(), env...)
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v: %s", op, host, err, out)
		}
		return string(out)
	}
	for host, want := range map[string]string{
		"gitlab.example.com": "username=oauth2\npassword=$MSB_GITLAB_TOKEN\n",
		"github.com":         "username=x-access-token\npassword=$MSB_GITHUB_TOKEN\n",
		"gitea.example.com":  "", // a git host whose token is not in this session
		"track.example.com":  "",
		"evil.example.com":   "",
		"":                   "",
	} {
		if got := ask(gitHostsEnv, "get", host); got != want {
			t.Errorf("get %q: %q, ожидали %q", host, got, want)
		}
	}
	if got := ask(gitHostsEnv, "store", "github.com"); got != "" {
		t.Errorf("store: %q", got)
	}
	// A box older than the image passes no BOX_GIT_HOSTS: only the GitLab, as before.
	legacy := gitHostsEnv[1:]
	if got := ask(legacy, "get", "gitlab.example.com"); got != "username=oauth2\npassword=$MSB_GITLAB_TOKEN\n" {
		t.Errorf("без BOX_GIT_HOSTS, GitLab: %q", got)
	}
	if got := ask(legacy, "get", "github.com"); got != "" {
		t.Errorf("без BOX_GIT_HOSTS, GitHub: %q", got)
	}
}

// The hook rewrites SSH addresses of every git host to HTTPS and gives Go a
// ~/.netrc line per host with a placeholder (only 0600, only hosts with a token).
func TestGitHTTPSHook(t *testing.T) {
	needJQ(t)
	run := func(home string, env []string) {
		t.Helper()
		cmd := exec.Command("sh", "../../images/base/git-https.sh")
		cmd.Env = vmEnv(home, env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	insteadOf := func(home, host string) []string {
		t.Helper()
		cmd := exec.Command("git", "config", "--global", "--get-all", "url.https://"+host+"/.insteadOf")
		cmd.Env = vmEnv(home)
		out, _ := cmd.Output()
		return strings.Fields(string(out))
	}

	home := t.TempDir()
	run(home, gitHostsEnv)
	run(home, gitHostsEnv) // a bb machine runs the hooks again on restart
	for _, host := range []string{"gitlab.example.com", "github.com", "gitea.example.com"} {
		want := []string{"git@" + host + ":", "ssh://git@" + host + "/"}
		if got := insteadOf(home, host); !slices.Equal(got, want) {
			t.Errorf("%s: insteadOf %v, ожидали %v", host, got, want)
		}
	}
	if got := insteadOf(home, "track.example.com"); len(got) > 0 {
		t.Errorf("не git-хост переписан: %v", got)
	}
	netrc := filepath.Join(home, ".netrc")
	data, err := os.ReadFile(netrc)
	if err != nil {
		t.Fatal(err)
	}
	want := "machine gitlab.example.com login oauth2 password $MSB_GITLAB_TOKEN\n" +
		"machine github.com login x-access-token password $MSB_GITHUB_TOKEN\n"
	if string(data) != want {
		t.Errorf(".netrc:\n%s\nожидали:\n%s", data, want)
	}
	if fi, _ := os.Stat(netrc); fi == nil || fi.Mode().Perm() != 0o600 {
		t.Errorf(".netrc: права %v", fi.Mode())
	}

	// Without BOX_GIT_HOSTS (older box): only the GitLab, as before.
	home = t.TempDir()
	run(home, gitHostsEnv[1:])
	if got := insteadOf(home, "github.com"); len(got) > 0 {
		t.Errorf("без BOX_GIT_HOSTS переписан GitHub: %v", got)
	}
	if got := insteadOf(home, "gitlab.example.com"); len(got) != 2 {
		t.Errorf("без BOX_GIT_HOSTS GitLab не переписан: %v", got)
	}
	if data, _ := os.ReadFile(filepath.Join(home, ".netrc")); string(data) != "machine gitlab.example.com login oauth2 password $MSB_GITLAB_TOKEN\n" {
		t.Errorf("без BOX_GIT_HOSTS .netrc: %q", data)
	}

	// No git hosts, no tokens: nothing is written, and the hook does not fail VM start.
	home = t.TempDir()
	run(home, nil)
	if _, err := os.Stat(filepath.Join(home, ".netrc")); err == nil {
		t.Error(".netrc без git-хостов")
	}
}
