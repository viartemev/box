package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"box/internal/config"
	"box/internal/dns"
	"box/internal/sandbox"
)

// ps lists session sandboxes: running ones and those kept after they ended
// (for tasks with the repo, the outcome and the MR), then the last sessions
// from the journal.
func ps(args []string) error {
	fs := flag.NewFlagSet("ps", flag.ContinueOnError)
	n := fs.Int("n", 10, "сколько последних сессий из журнала показать")
	if _, err := parseFlags(fs, args, 0); err != nil {
		return err
	}
	if *n < 0 {
		return errors.New("использование: box ps [-n N]")
	}
	liveErr := printLiveSessions()
	if *n == 0 {
		return liveErr
	}
	events, err := readJournal(journalPath())
	if err != nil {
		return errors.Join(liveErr, err)
	}
	home, _ := os.UserHomeDir()
	fmt.Println()
	printHistory(os.Stdout, sessions(events), *n, home)
	return liveErr
}

func printLiveSessions() error {
	stopped, running, err := sessionSandboxes()
	if err != nil {
		return err
	}
	msb, err := sandbox.Msb()
	if err != nil {
		return err
	}
	host := ""
	if cfg, err := config.Load(); err == nil {
		host = gitlabHost(cfg)
	}
	for _, name := range running {
		line := ""
		if isTaskSandbox(name) {
			r := inspectTask(msb, name, true, host)
			line = psLine(name, &r)
		} else {
			line = fmt.Sprintf("%-34s работает", name)
		}
		if n := countPolicyBlocks(policyLogPath(), name); n > 0 {
			line += fmt.Sprintf("  (заблокировано policy: %d — box logs --policy %s)", n, name)
		}
		fmt.Println(line)
	}
	stoppedTasks := false
	for _, name := range stopped {
		if isTaskSandbox(name) {
			r := inspectTask(msb, name, false, host)
			fmt.Println(psLine(name, &r))
			stoppedTasks = true
		} else {
			fmt.Println(psLine(name, nil))
		}
	}
	if len(stopped)+len(running) == 0 {
		fmt.Println("песочниц сессий нет")
	}
	if stoppedTasks {
		fmt.Println("\nлог задачи: box logs <имя>; после восстановления: box clean session <имя>")
	}
	return nil
}

// logs shows what a session printed (or DNS/policy logs); with -f it follows.
func logs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	follow := fs.Bool("f", false, "следить за выводом, пока задача идёт")
	showDNS := fs.Bool("dns", false, "показать лог DNS-резолвера")
	showPolicy := fs.Bool("policy", false, "показать лог запрещённых прокси запросов")
	tailN := fs.Int("n", 200, "сколько последних строк показать для --dns/--policy (0 — все)")
	pos, err := parseFlags(fs, args, -1)
	if err != nil {
		return err
	}
	if *showDNS && *showPolicy {
		return errors.New("укажите что-то одно: --dns или --policy")
	}
	if *showDNS {
		if len(pos) > 0 {
			return errors.New("использование: box logs --dns [-f] [-n N]")
		}
		return followLogFile(os.Stdout, dns.LogPath(), *tailN, *follow, "")
	}
	if *showPolicy {
		filter := ""
		if len(pos) == 1 && strings.HasPrefix(pos[0], "box-") {
			filter = pos[0]
		} else if len(pos) > 0 {
			return errors.New("использование: box logs --policy [-f] [-n N] [<имя песочницы>]")
		}
		return followLogFile(os.Stdout, policyLogPath(), *tailN, *follow, filter)
	}
	if len(pos) != 1 || !strings.HasPrefix(pos[0], "box-") {
		return errors.New("использование: box logs [-f] <имя песочницы из box ps> (или --dns / --policy)")
	}
	name := pos[0]
	// A session in the background writes its own log: it outlives the sandbox.
	if f, err := os.Open(sessionLogPath(name)); err == nil {
		defer f.Close()
		return copyLog(os.Stdout, f, *follow)
	}
	msb, err := sandbox.Msb()
	if err != nil {
		return err
	}
	msbArgs := []string{"logs"}
	if *follow {
		msbArgs = append(msbArgs, "-f")
	}
	cmd := exec.Command(msb, append(msbArgs, name)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// followLogFile prints the last tailLines lines of path (filtering by session
// token when filter != "") and, when follow is true, streams new lines.
func followLogFile(out io.Writer, path string, tailLines int, follow bool, filter string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("лога %s пока нет", path)
		}
		return err
	}
	pos := int64(len(data))
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(data) == 0 {
		lines = nil
	}
	if filter != "" {
		lines = filterLogLines(lines, filter)
	}
	if tailLines > 0 && len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
	if !follow {
		return nil
	}
	var partial string
	for {
		time.Sleep(300 * time.Millisecond)
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		if fi.Size() < pos {
			pos = 0
			partial = ""
		}
		if fi.Size() == pos {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		_, _ = f.Seek(pos, io.SeekStart)
		chunk, _ := io.ReadAll(f)
		f.Close()
		if len(chunk) == 0 {
			continue
		}
		pos += int64(len(chunk))
		text := partial + string(chunk)
		lastNL := strings.LastIndexByte(text, '\n')
		if lastNL < 0 {
			partial = text
			continue
		}
		partial = text[lastNL+1:]
		for _, line := range strings.Split(text[:lastNL], "\n") {
			if filter == "" || strings.Contains(line, " "+filter+" ") {
				fmt.Fprintln(out, line)
			}
		}
	}
}

func filterLogLines(lines []string, session string) []string {
	needle := " " + session + " "
	var out []string
	for _, line := range lines {
		if strings.Contains(line, needle) {
			out = append(out, line)
		}
	}
	return out
}

func countPolicyBlocks(path, session string) int {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return 0
	}
	return len(filterLogLines(strings.Split(string(data), "\n"), session))
}
