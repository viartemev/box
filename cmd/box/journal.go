package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"box/internal/config"
	"box/internal/sandbox"
)

// The session journal answers "which sessions ran, where, with what, how did
// they end and what was blocked" after the sandboxes are gone: msb's log of a
// sandbox is deleted with it, and the resolver's log is shared by all sessions.
//
// One line per event, not per session: a start is written before the VM boots,
// so a session that box never saw end (kill -9, a reboot) still leaves a trace,
// and bb machines fit the same format. An end line repeats the start's fields, so one line answers
// everything about a finished session; box ps joins the pairs.

const (
	eventStart = "start"
	eventEnd   = "end"
)

// maxJournalSize is when the journal is moved to .1: a line is under 1 KB, so
// that is thousands of sessions.
const maxJournalSize = 4 << 20

// taskExcerpt is how much of a task's text is kept. Enough to recognize the
// task in box ps; the whole text is in the MR. The journal outlives every
// sandbox and is rotated, not deleted, so a token pasted into a task would
// stay there for good: the less of it is copied, the better.
const taskExcerpt = 80

type journalEntry struct {
	Event    string    `json:"event"`
	Time     time.Time `json:"time"`
	Name     string    `json:"name"` // sandbox or bb machine
	Mode     string    `json:"mode,omitempty"`
	Agent    string    `json:"agent,omitempty"` // machine: the agents of the machine image
	Dir      string    `json:"dir,omitempty"`
	Repo     string    `json:"repo,omitempty"`
	Task     string    `json:"task,omitempty"` // first taskExcerpt characters
	Services []string  `json:"services,omitempty"`
	Docker   bool      `json:"docker,omitempty"`
	// Detached: box task -d, box ask -d.
	Detached bool `json:"detached,omitempty"`
	Exec     bool `json:"exec,omitempty"` // box exec: run by an orchestrator

	// Only in end events.
	Started    *time.Time `json:"started,omitempty"`
	Exit       *int       `json:"exit,omitempty"`
	Error      string     `json:"error,omitempty"` // box failed to run the sandbox at all
	Violations int        `json:"violations,omitempty"`
	// Denied are the names the resolver refused during the session. It is
	// shared, so names of sessions running at the same time end up here too.
	Denied []string `json:"denied_hosts,omitempty"`
	Report string   `json:"report,omitempty"`
	// Outcome and MR of a background session: nobody saw its terminal.
	Outcome string `json:"outcome,omitempty"`
	MR      string `json:"mr,omitempty"`
}

func journalPath() string { return filepath.Join(boxHome(), "logs", "sessions.jsonl") }

// journal appends an event. A session never fails because of its journal:
// errors only warn.
func journal(e journalEntry) {
	if err := appendJournal(journalPath(), e, maxJournalSize); err != nil {
		fmt.Fprintln(os.Stderr, "box: предупреждение: журнал сессий:", err)
	}
}

// sessionEntry describes a session about to start: names only, no secrets.
func sessionEntry(cfg *config.Config, name string, s sandbox.Session) journalEntry {
	e := journalEntry{
		Event: eventStart, Time: now(), Name: name, Mode: s.Mode, Agent: s.Agent,
		Repo: s.Repo, Task: excerpt(s.Prompt, taskExcerpt), Docker: s.Docker, Detached: s.Detach,
		// Only box exec runs the agent bare, with the caller's own flags.
		Exec: s.Bare,
	}
	if s.Workdir != "" {
		e.Dir, _ = filepath.Abs(s.Workdir)
	}
	// What the sandbox was really given: with --docker and a project profile's
	// services, not only the mode's.
	e.Services, _ = sandbox.SessionServices(cfg, s)
	return e
}

// ended turns a start event into the session's end event.
func (e journalEntry) ended(at time.Time, runErr error, b blocked, report string) journalEntry {
	started := e.Time
	e.Event, e.Time, e.Started = eventEnd, at, &started
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(runErr, &exit):
		code = exitCode(exit)
	case runErr != nil:
		code = -1
		e.Error = runErr.Error()
	}
	e.Exit = &code
	e.Violations, e.Denied, e.Report = b.violations, b.hosts, report
	return e
}

func now() time.Time { return time.Now().Truncate(time.Second) }

// excerpt returns the first n characters of s on one line.
func excerpt(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// statJournal is os.Stat; tests replace it to land between another process's
// rename and the next open.
var statJournal = os.Stat

// appendJournal adds one line to the journal, readable only by the user. A
// journal over maxSize is moved to .1 first, keeping one previous file, as
// with dns.log. Several box processes may write at once: the line goes out in
// one write to a file opened for append, and rotation happens under a lock.
func appendJournal(path string, e journalEntry, maxSize int64) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	for range 3 {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			f.Close()
			return err
		}
		have, err1 := f.Stat()
		cur, err2 := statJournal(path)
		switch {
		case err1 == nil && errors.Is(err2, fs.ErrNotExist), err1 == nil && err2 == nil && !os.SameFile(have, cur):
			// Another box rotated the file while this one waited for the lock:
			// it is .1 now, and the new one may not even exist yet.
			f.Close()
			continue
		case err1 != nil || err2 != nil:
			f.Close()
			return errors.Join(err1, err2)
		case have.Size() > maxSize:
			err := os.Rename(path, path+".1")
			f.Close()
			if err != nil {
				return err
			}
			continue
		}
		_ = f.Chmod(0o600) // a file created by hand or by an older box
		_, err = f.Write(append(line, '\n'))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	}
	return errors.New("журнал всё время ротируется другим процессом")
}

// readJournal returns the events of the previous and the current file, oldest
// first. Lines that do not parse (a torn write, a hand edit) are skipped.
func readJournal(path string) ([]journalEntry, error) {
	var out []journalEntry
	for _, p := range []string{path + ".1", path} {
		f, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			var e journalEntry
			if json.Unmarshal(sc.Bytes(), &e) == nil && e.Name != "" {
				out = append(out, e)
			}
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// historyRow is one session: its start joined with its end, when both are known.
type historyRow struct {
	journalEntry           // the start, with the outcome of the end when there is one
	start, end   time.Time // zero when not in the journal
}

// sessions joins start and end events into sessions, in the order they started.
// An end closes the latest open start of the same name: bb machines reuse names.
func sessions(events []journalEntry) []historyRow {
	var rows []historyRow
	open := map[string]int{}
	for _, e := range events {
		switch e.Event {
		case eventStart:
			open[e.Name] = len(rows)
			rows = append(rows, historyRow{journalEntry: e, start: e.Time})
		case eventEnd:
			i, ok := open[e.Name]
			if !ok {
				row := historyRow{journalEntry: e, end: e.Time}
				if e.Started != nil {
					row.start = *e.Started
				}
				rows = append(rows, row)
				continue
			}
			delete(open, e.Name)
			// What the session was comes from its start (box machine rm knows only
			// the name), how it ended from the end.
			r := &rows[i]
			r.Event, r.Time, r.Started, r.end = e.Event, e.Time, e.Started, e.Time
			r.Exit, r.Error, r.Violations, r.Denied, r.Report = e.Exit, e.Error, e.Violations, e.Denied, e.Report
			r.Outcome, r.MR = e.Outcome, e.MR
		}
	}
	return rows
}

func printHistory(out io.Writer, rows []historyRow, n int, home string) {
	if len(rows) == 0 {
		fmt.Fprintln(out, "сессий в журнале нет:", journalPath())
		return
	}
	if len(rows) > n {
		rows = rows[len(rows)-n:]
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "НАЧАЛО\tДЛИТ.\tРЕЖИМ\tАГЕНТ\tГДЕ\tИТОГ\tЗАБЛОКИРОВАНО")
	for _, r := range rows {
		start, took := "?", "—"
		if !r.start.IsZero() {
			start = r.start.Local().Format("2006-01-02 15:04")
			if !r.end.IsZero() {
				took = duration(r.end.Sub(r.start))
			}
		}
		mode := r.Mode
		if r.Docker {
			mode += "+docker"
		}
		result := outcome(r)
		if r.Detached {
			result += " · box logs " + r.Name
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", start, took, dash(mode), dash(r.Agent),
			dash(where(r.journalEntry, home)), result, dash(blockedText(r.journalEntry)))
	}
	w.Flush()
	fmt.Fprintln(out, "\nподробно (сервисы, текст задачи, отчёт):", journalPath())
}

func where(e journalEntry, home string) string {
	switch {
	case e.Repo != "":
		return e.Repo
	case e.Dir != "":
		if home != "" && strings.HasPrefix(e.Dir, home+"/") {
			return "~" + strings.TrimPrefix(e.Dir, home)
		}
		return e.Dir
	}
	return e.Name // a bb machine
}

func outcome(r historyRow) string {
	switch {
	case r.end.IsZero() && r.Detached:
		return "в фоне или прервана"
	case r.end.IsZero() && r.Mode == "machine":
		return "машина не удалена"
	case r.end.IsZero():
		return "идёт или прервана"
	case r.Outcome != "" && r.MR != "":
		return r.Outcome + ": " + r.MR
	case r.Outcome != "":
		return r.Outcome
	case r.Mode == "machine" && r.Exit == nil:
		return "удалена"
	case r.Error != "":
		return "не запустилась"
	case r.Exit == nil:
		return "завершена"
	}
	s := fmt.Sprintf("код %d", *r.Exit)
	if r.Report != "" {
		s += ", есть отчёт"
	}
	return s
}

func blockedText(e journalEntry) string {
	var parts []string
	if e.Violations > 0 {
		parts = append(parts, fmt.Sprintf("подмен %d", e.Violations))
	}
	if len(e.Denied) > 0 {
		hosts := e.Denied
		if len(hosts) > 3 {
			hosts = append(hosts[:3:3], "…")
		}
		parts = append(parts, fmt.Sprintf("имён %d: %s", len(e.Denied), strings.Join(hosts, ", ")))
	}
	return strings.Join(parts, "; ")
}

func duration(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	switch {
	case m < 1:
		return "<1м"
	case m < 60:
		return fmt.Sprintf("%dм", m)
	case m < 24*60:
		return fmt.Sprintf("%dч%02dм", m/60, m%60)
	}
	return fmt.Sprintf("%dд%dч", m/(24*60), m%(24*60)/60)
}
