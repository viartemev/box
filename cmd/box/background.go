package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"box/internal/config"
	"box/internal/sandbox"
)

// A session in the background (box task -d, box ask -d) is the same session
// as in a terminal, run by a box process of its own: the same volumes, rules
// proxy, journal, report and cleanup. Only its terminal is a log file, and its
// end comes as a notification.

// backgroundSession is what box hands to `box __session` on stdin. No secret
// is in it: the child reads the tokens itself.
type backgroundSession struct {
	Entry   journalEntry
	Session sandbox.Session
	Fresh   bool
	History bool
}

func sessionLogDir() string { return filepath.Join(boxHome(), "logs", "sessions") }

func sessionLogPath(name string) string { return filepath.Join(sessionLogDir(), name+".log") }

// startBackground starts every session in a box process of its own and
// returns. One that does not start does not stop the others.
func startBackground(cfg *config.Config, sessions []sandbox.Session, o sessionOptions) error {
	// The login prompt and the image build happen once here, in the terminal.
	// Per-session runtime setup (DNS, rotation, auth commands) runs in each child.
	if err := prepareInteractiveSession(cfg, sessions[0].Agent); err != nil {
		return err
	}
	var started []sandbox.Session
	var failed []string
	names := map[string]bool{}
	for _, s := range sessions {
		if s.Workdir != "" && !filepath.IsAbs(s.Workdir) {
			abs, err := filepath.Abs(s.Workdir)
			if err != nil {
				failed = append(failed, fmt.Sprintf("%s: %v", cmpRepo(s), err))
				continue
			}
			s.Workdir = abs
		}
		// Same second, same random suffix: the name is also the log's.
		for s.Name == "" || names[s.Name] {
			s.Name = sandbox.SessionName(s.Mode)
		}
		names[s.Name] = true
		if err := spawnBackground(backgroundSession{Entry: sessionEntry(cfg, s.Name, s), Session: s, Fresh: o.fresh, History: o.history}); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", cmpRepo(s), err))
			continue
		}
		started = append(started, s)
	}
	switch {
	case len(sessions) > 1 && len(started) > 0:
		fmt.Fprintf(os.Stderr, "box: запущено задач в фоне: %d\n", len(started))
		for _, s := range started {
			fmt.Fprintf(os.Stderr, "  %-40s %s\n", s.Repo, s.Name)
		}
		fmt.Fprintln(os.Stderr, "  ход работы: box logs -f <имя>; все задачи: box ps")
	case len(started) == 1 && started[0].Mode == "task":
		fmt.Fprintf(os.Stderr, `box: задача запущена в фоне: %[1]s
  ход работы:  box logs -f %[1]s
  все задачи:  box ps
`, started[0].Name)
	case len(started) == 1:
		fmt.Fprintf(os.Stderr, `box: вопрос в фоне: %[1]s
  ответ:  box logs %[1]s (пока агент думает — box logs -f %[1]s)
`, started[0].Name)
	}
	if len(started) > 0 && canNotify(cfg) {
		fmt.Fprintln(os.Stderr, "  о завершении придёт уведомление")
	}
	if len(failed) > 0 {
		return fmt.Errorf("не запущены:\n  %s", strings.Join(failed, "\n  "))
	}
	return nil
}

// cmpRepo names a session in an error: its repo, or its sandbox.
func cmpRepo(s sandbox.Session) string {
	if s.Repo != "" {
		return s.Repo
	}
	return s.Name
}

// spawnBackground runs `box __session` in a session of its own, so that it
// outlives this terminal, with the log file as its output. The child holds a
// lock on the log for as long as it lives (sessionAlive).
func spawnBackground(b backgroundSession) (launchErr error) {
	self, err := selfExecutable()
	if err != nil {
		return err
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(sessionLogDir(), 0o700); err != nil {
		return err
	}
	path := sessionLogPath(b.Session.Name)
	log, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	// Its own descriptor: the lock must end with the child, not with msb,
	// which inherits the child's output.
	lock, err := os.Open(path)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	in, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer in.Close()
	cmd := exec.Command(self, "__session")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, log, log
	cmd.ExtraFiles = []*os.File{lock} // fd 3, see backgroundChild
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := appendJournal(journalPath(), b.Entry, maxJournalSize); err != nil {
		w.Close()
		return fmt.Errorf("журнал фоновых сессий: %w", err)
	}
	defer func() {
		if launchErr != nil {
			journal(b.Entry.ended(now(), launchErr, blocked{}, ""))
		}
	}()
	if err := cmd.Start(); err != nil {
		w.Close()
		return err
	}
	_, err = w.Write(data)
	w.Close()
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	return cmd.Process.Release()
}

// backgroundLockFD is where spawnBackground leaves the lock on the log.
const backgroundLockFD = 3

// backgroundChild is `box __session`: it runs the session it reads from in to
// its end, as box in a terminal would, and says how it ended.
func backgroundChild(in io.Reader) error {
	// The lock is this process's, not msb's: msb must not inherit it.
	syscall.CloseOnExec(backgroundLockFD)
	var b backgroundSession
	if err := json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&b); err != nil {
		return fmt.Errorf("__session запускает сам box: %w", err)
	}
	s := b.Session
	if !s.Detach || !sandbox.IsSession(s.Name) {
		return errors.New("__session запускает сам box")
	}
	cfg, err := config.Load()
	if err == nil {
		// Checked by the parent already; here again, because this is the process that mounts.
		if err = sandbox.Check(cfg, s); err == nil {
			err = runSession(cfg, s, sessionOptions{fresh: b.Fresh, history: b.History, backgroundEntry: &b.Entry})
		}
	}
	if b.Entry.Event == eventStart {
		end := b.Entry.ended(now(), err, blocked{}, "")
		end.Outcome = taskFailed
		journal(end)
	}
	if err != nil && cfg == nil {
		return err
	}
	r := backgroundResult(cfg, s, err)
	if s.Mode == "task" {
		notifyTask(cfg, r)
	} else {
		notifyAnswer(r)
	}
	return err
}

// backgroundResult is how a background session ended, for the journal and
// the notification. A task's outcome and MR are the lines box-task printed to
// the log; the agent writes there too, so this is for display only.
func backgroundResult(cfg *config.Config, s sandbox.Session, runErr error) taskResult {
	r := taskResult{Name: s.Name, Repo: s.Repo}
	switch {
	case s.Mode == "task":
		r.State, r.MR = taskState(logTail(sessionLogPath(s.Name)), gitlabHost(cfg))
	case runErr == nil:
		r.State = answerReady
	default:
		r.State = taskFailed
	}
	return r
}

// taskLogTail is how much of a log box reads for the outcome: the agent may
// print a lot, and box-task's lines are at the end.
const taskLogTail = 64 << 10

// logTail returns the end of a log file, "" if it cannot be read.
func logTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > taskLogTail {
		_, _ = f.Seek(-taskLogTail, io.SeekEnd)
	}
	data, _ := io.ReadAll(f)
	return string(data)
}

// sessionLogTail is the end of a session's output: the log file of a
// background session, else msb's log of the sandbox.
func sessionLogTail(msb, name string) string {
	if _, err := os.Stat(sessionLogPath(name)); err == nil {
		return logTail(sessionLogPath(name))
	}
	out, _ := exec.Command(msb, "logs", "--tail", "300", name).Output()
	return string(out)
}

// sessionAlive reports whether the box process of a background session still
// runs: it holds a lock on the log, which ends with it however it dies.
func sessionAlive(log *os.File) bool {
	if err := syscall.Flock(int(log.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(log.Fd()), syscall.LOCK_UN)
	return false
}

// copyLog prints a session's log; with follow it goes on until the session ends.
func copyLog(out io.Writer, log *os.File, follow bool) error {
	for {
		alive := follow && sessionAlive(log)
		// After the check: what the session wrote last is not left behind.
		if _, err := io.Copy(out, log); err != nil {
			return err
		}
		if !alive {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// cleanSession removes only the named session. Its local log can outlive its VM.
func cleanSession(name string) error {
	stopped, active, err := sessionSandboxes()
	if err != nil {
		return err
	}
	if slices.Contains(active, name) {
		return fmt.Errorf("сессия %s ещё работает", name)
	}
	path := sessionLogPath(name)
	f, err := os.Open(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if f != nil {
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return fmt.Errorf("лог %s занят: %w", name, err)
		}
	}
	if slices.Contains(stopped, name) {
		if err := (&sandbox.Plan{Name: name}).Remove(); err != nil {
			return err
		}
	} else if f == nil {
		return fmt.Errorf("нет сессии %s", name)
	}
	if f != nil {
		return os.Remove(path)
	}
	return nil
}
