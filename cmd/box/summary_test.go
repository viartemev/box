package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestViolationsFromMsbLog(t *testing.T) {
	// A record as msb 0.7.14 writes it.
	line := `2026-11-17T18:00:56.341929Z  WARN microsandbox_network::engine::secrets::handler: secret violation: placeholder detected where substitution or passthrough is not permitted action=block-and-log secret_env_var=GITLAB_TOKEN placeholder=$MSB_GITLAB_TOKEN protocol=http/1.1 sni=registry.npmjs.org host=registry.npmjs.org method=GET path=/x location=header match_form=raw guest_dst=104.16.9.34:443 http2_stream_id=`
	recs := parseViolations("boot\n" + line + "\n" + line + "\n")
	got, total := summarize(recs, nil), len(recs)
	// The placeholder itself is what has to be named: it is the literal that the
	// user has to find in the files the agent read.
	want := []string{"$MSB_GITLAB_TOKEN → GET https://registry.npmjs.org/x (2 раз)"}
	if !slices.Equal(got, want) || total != 2 {
		t.Errorf("got %v (%d), want %v (2)", got, total, want)
	}
}

func TestDeniedHostsSkipNoise(t *testing.T) {
	log := "[INFO] deny PTR _companion-link._tcp.local.\n[INFO] deny A evil.example.com.\n[INFO] deny AAAA evil.example.com.\n" +
		"[INFO] allow public A api.anthropic.com. NOERROR\n[INFO] deny A wpad.\n[INFO] deny A Pypi.org.\n" +
		"[INFO] deny A sdmntprwestus.oaiusercontent.com.\n"
	if got := deniedHosts(strings.NewReader(log)); !slices.Equal(got, []string{"evil.example.com", "pypi.org"}) {
		t.Errorf("got %v", got)
	}
}

// The summary reads the resolver's log from the session's start to its end,
// however much was written: only the first 4 MB were read, and a name denied
// after them was missing from the summary and the journal.
func TestDeniedHostsAfterLongLog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MSB_HOME", t.TempDir())
	dns := filepath.Join(home, ".box", "logs", "dns.log")
	os.MkdirAll(filepath.Dir(dns), 0o700)
	os.WriteFile(dns, []byte("[INFO] deny A before.example.com.\n"), 0o600)
	w := watchSession("box-x")
	f, _ := os.OpenFile(dns, os.O_APPEND|os.O_WRONLY, 0)
	noise := strings.Repeat("[INFO] allow public A api.anthropic.com. NOERROR\n", 120_000) // > 5 MB
	f.WriteString(noise + "[INFO] deny A late.example.com.\n")
	f.Close()
	if got := w.report().hosts; !slices.Equal(got, []string{"late.example.com"}) {
		t.Errorf("got %v", got)
	}
}

func TestRuntimeLogInMsbHome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	msbHome := t.TempDir()
	t.Setenv("MSB_HOME", msbHome)
	want := filepath.Join(msbHome, "sandboxes", "box-x", "logs", "runtime.log")
	if got := watchSession("box-x").runtimeLog; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// A violation is reported while the session runs, once per request, and one on
// the agent's model host ends the session: the agent's context keeps sending
// the same literal, so its next request would be blocked as well.
func TestPollReportsOnceAndFlagsModelHost(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runtime.log")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w := &sessionWatch{runtimeLog: log, llm: map[string]bool{"llm.example": true}}
	add := func(host string) {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fmt.Fprintf(f, "WARN secret violation: placeholder detected action=block-and-log secret_env_var=GITLAB_TOKEN placeholder=$MSB_GITLAB_TOKEN host=%s method=POST path=/v1/x\n", host)
	}

	add("service.example")
	fresh, fatal := w.poll()
	if !slices.Equal(fresh, []string{"$MSB_GITLAB_TOKEN → POST https://service.example/v1/x"}) {
		t.Errorf("first poll: %v", fresh)
	}
	if fatal != nil {
		t.Errorf("a service host is not the model: %v", fatal)
	}
	// The same request again: counted by the summary, not printed twice.
	add("service.example")
	if fresh, _ := w.poll(); len(fresh) != 0 {
		t.Errorf("repeated request printed again: %v", fresh)
	}

	add("llm.example")
	fresh, fatal = w.poll()
	if fatal == nil || fatal.Host != "llm.example" {
		t.Fatalf("model host not flagged: %v (fresh %v)", fatal, fresh)
	}
	if len(fresh) != 1 {
		t.Errorf("want one fresh line, got %v", fresh)
	}
}

// A violation line flushed in two writes must not be split across polls.
func TestPollWaitsForCompleteLine(t *testing.T) {
	log := filepath.Join(t.TempDir(), "runtime.log")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w := &sessionWatch{runtimeLog: log, llm: map[string]bool{"llm.example": true}}
	appendStr := func(s string) {
		f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}

	appendStr("WARN secret violation: placeholder detected action=block-and-log secret_env_var=GITLAB_TOKEN ")
	if fresh, fatal := w.poll(); len(fresh) != 0 || fatal != nil {
		t.Fatalf("incomplete line must not advance offset: fresh=%v fatal=%v", fresh, fatal)
	}
	appendStr("placeholder=$MSB_GITLAB_TOKEN host=llm.example method=POST path=/v1/x\n")
	fresh, fatal := w.poll()
	if fatal == nil || fatal.Host != "llm.example" || len(fresh) != 1 {
		t.Fatalf("completed line not parsed: fresh=%v fatal=%v", fresh, fatal)
	}
}

func TestHasSandboxProcess(t *testing.T) {
	ps := strings.Join([]string{
		"COMMAND",
		"ps -axo command",
		"sh -c echo --name box-x",
		"/Users/u/.microsandbox/bin/msb run --name box-x-extra",
		"/Users/u/.microsandbox/bin/msb run --name box-x -c 4",
	}, "\n")
	if !hasSandboxProcess(ps, "box-x") {
		t.Error("exact msb sandbox process not matched")
	}
	if hasSandboxProcess("sh -c echo --name box-x\n/Users/u/.microsandbox/bin/msb run --name box-x-extra\n", "box-x") {
		t.Error("non-msb or prefix sandbox name must not match")
	}
}

// lockedBuf is written from the test goroutine and by os/exec copying the
// command's stderr; the order of the lines is what the test is about.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestWaitNoiseHelper is the child process of the wait tests: msb run, which
// goes down when its sandbox is stopped. On SIGTERM (what the stop stub sends)
// it complains the way msb does and leaves with the code of its mode.
func TestWaitNoiseHelper(t *testing.T) {
	mode := os.Getenv("BOX_WAIT_HELPER")
	if mode == "" {
		t.Skip("helper process of the session watcher tests")
	}
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	fmt.Fprintln(os.Stderr, "ready")
	select {
	case <-c:
	case <-time.After(30 * time.Second):
	}
	fmt.Fprintln(os.Stderr, "error: msb shutdown noise")
	if mode == "clean" {
		os.Exit(0)
	}
	os.Exit(1)
}

// watcherTest starts the helper with a violation already in the log and returns
// the watcher, its output and where stop lands.
func watcherTest(t *testing.T, mode string) (w *sessionWatch, out *lockedBuf, stopped *string, cmd *exec.Cmd) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "runtime.log")
	line := "WARN secret violation: placeholder detected action=block-and-log secret_env_var=GITLAB_TOKEN placeholder=$MSB_GITLAB_TOKEN host=llm.example method=POST path=/v1/chat/completions\n"
	if err := os.WriteFile(log, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	out = &lockedBuf{}
	stopped = new(string)
	cmd = exec.Command(os.Args[0], "-test.run=TestWaitNoiseHelper")
	cmd.Env = append(os.Environ(), "BOX_WAIT_HELPER="+mode)
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	// Wait until the helper has installed its signal handling.
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(out.String(), "ready"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("helper did not start")
		}
	}
	w = &sessionWatch{
		runtimeLog: log,
		llm:        map[string]bool{"llm.example": true},
		out:        out,
		stop: func(name string) error {
			*stopped = name
			// The real msb stop takes the sandbox down and msb run with it.
			return cmd.Process.Signal(syscall.SIGTERM)
		},
	}
	return w, out, stopped, cmd
}

// A block on the model host stops the sandbox at once. Nothing is written while
// the agent owns the terminal; the explanation is the last thing on the screen.
func TestWaitStopsSandboxAndExplainsLast(t *testing.T) {
	w, out, stopped, cmd := watcherTest(t, "fail")
	if err := w.wait(cmd, "box-x"); err == nil {
		t.Fatal("a session that ended with an error must return it")
	}
	if *stopped != "box-x" {
		t.Errorf("sandbox not stopped: %q", *stopped)
	}
	got := out.String()
	block, noise, explain := strings.Index(got, "box: заблокировано"), strings.Index(got, "msb shutdown noise"), strings.Index(got, "песочница остановлена")
	if block < 0 || noise < 0 || explain < 0 {
		t.Fatalf("missing messages:\n%s", got)
	}
	if !(noise < block && block < explain) {
		t.Errorf("order: noise=%d blocked=%d explain=%d\n%s", noise, block, explain, got)
	}
}

// An agent that exits with 0 on the interrupt still ends the session as a failure.
func TestWaitCleanExitAfterBlockIsError(t *testing.T) {
	w, _, _, cmd := watcherTest(t, "clean")
	if err := w.wait(cmd, "box-x"); !errors.Is(err, errPolicyViolation) {
		t.Fatalf("want errPolicyViolation, got %v", err)
	}
}

func TestSessionWatchPollNetwork(t *testing.T) {
	dir := t.TempDir()
	dnsLog := filepath.Join(dir, "dns.log")
	policyLog := filepath.Join(dir, "policy.log")
	if err := os.WriteFile(dnsLog, []byte("[INFO] deny A old.example.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyLog, []byte("2026-11-30T10:00:00Z box-other gitlab.corp POST /x запрещено: r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	w := &sessionWatch{
		sandboxName: "box-1",
		dnsLog:      dnsLog,
		dnsOffset:   int64(len("[INFO] deny A old.example.\n")),
		dnsLive:     int64(len("[INFO] deny A old.example.\n")),
		policyLog:   policyLog,
		policyLive:  int64(len("2026-11-30T10:00:00Z box-other gitlab.corp POST /x запрещено: r\n")),
		out:         &out,
	}

	appendLine := func(path, line string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fmt.Fprintln(f, line)
	}
	appendLine(dnsLog, "[INFO] deny A blocked.example.")
	appendLine(policyLog, "2026-11-30T10:01:00Z box-other gitlab.corp DELETE /y запрещено: r")
	appendLine(policyLog, "2026-11-30T10:01:01Z box-1 gitlab.corp POST /api/v4/mr запрещено: read_only")

	hosts, policies := w.pollNetwork()
	if !slices.Equal(hosts, []string{"blocked.example"}) {
		t.Errorf("pollNetwork hosts = %v", hosts)
	}
	if !slices.Equal(policies, []string{"gitlab.corp POST /api/v4/mr запрещено: read_only"}) {
		t.Errorf("pollNetwork policies = %v", policies)
	}
	// Repeating the same entries should not re-emit them.
	appendLine(dnsLog, "[INFO] deny A blocked.example.")
	if h2, p2 := w.pollNetwork(); len(h2) != 0 || len(p2) != 0 {
		t.Errorf("expected deduplication, got hosts=%v policies=%v", h2, p2)
	}
	// report() still returns blocked.example in b.hosts for the journal,
	// without printing it again since pollNetwork already showed it.
	b := w.report()
	if !slices.Equal(b.hosts, []string{"blocked.example"}) {
		t.Errorf("report hosts = %v", b.hosts)
	}
	if strings.Contains(out.String(), "blocked.example") {
		t.Errorf("report printed already-shown host:\n%s", out.String())
	}
}
