package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"box/internal/config"
	"box/internal/sandbox"
)

// snapshot records the writable working copy before sandbox.Build: the plan
// takes the nested .git to mount read-only from it, and runReported compares
// against it after the session. One walk instead of two before the start.
func snapshot(cfg *config.Config, s *sandbox.Session) {
	if !reportsWorkdir(cfg, *s) {
		return
	}
	snap, err := sandbox.TakeSnapshot(s.Workdir)
	if err != nil {
		// Build then walks the folder itself: nested .git stay read-only.
		fmt.Fprintln(os.Stderr, "box: предупреждение: отчёта об изменениях после сессии не будет:", err)
		return
	}
	s.Snapshot = snap
}

// runReported runs the plan. In box mode it then lists what the agent changed
// that the host may execute later — for a terminal session and for box exec
// alike: bb runs the agent there with the thread's folder writable. The same
// goes for every extra folder mounted writable. In every mode it warns if a
// GitLab token died during the session, and the session goes to the journal.
func runReported(cfg *config.Config, plan *sandbox.Plan, s sandbox.Session, g *signalGuard, background *journalEntry) error {
	type watched struct {
		dir  string
		snap *sandbox.Snapshot
	}
	var snaps []watched
	if reportsWorkdir(cfg, s) && s.Snapshot != nil {
		// Taken before Build (snapshot): no second walk. Without it snapshot
		// has already said that there will be no report.
		snaps = append(snaps, watched{s.Workdir, s.Snapshot})
	}
	for _, dir := range rwMounts(s) {
		snap, err := sandbox.TakeSnapshot(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "box: предупреждение: отчёта об изменениях в %s после сессии не будет: %v\n", dir, err)
			continue
		}
		snaps = append(snaps, watched{dir, snap})
	}
	checkTokens := watchGitLabTokens(cfg, s)
	entry := sessionEntry(cfg, plan.Name, s)
	if background != nil {
		entry = *background
	} else {
		journal(entry)
	}
	// A signal before the VM boots ends box at once: the start must not stay
	// without its end.
	forget := g.onAbort(func() { journal(entry.ended(now(), errInterrupted, blocked{}, "")) })
	b, runErr := runPlan(cfg, plan, g)
	forget()
	checkTokens()
	// saved is the report path of the working copy: the journal points at it.
	var saved string
	for i, w := range snaps {
		path := report(w.snap, w.dir, plan.Name)
		if i == 0 && w.snap == s.Snapshot {
			saved = path
		}
	}
	end := entry.ended(now(), runErr, b, saved)
	if s.Detach {
		r := backgroundResult(cfg, s, runErr)
		end.Outcome, end.MR = r.State, r.MR
	}
	journal(end)
	if background != nil {
		*background = end
	}
	return runErr
}

// reportsWorkdir: the session writes to the host folder itself. It goes by the
// mount, not the mode's name: a rw mode from the user's config needs the report
// too.
func reportsWorkdir(cfg *config.Config, s sandbox.Session) bool {
	return writesHost(cfg, s.Mode)
}

// rwMounts are the extra host folders mounted writable.
func rwMounts(s sandbox.Session) []string {
	var dirs []string
	for _, m := range s.Mounts {
		if m.RW {
			dirs = append(dirs, m.Host)
		}
	}
	return dirs
}

// writesHost reports whether the mode mounts the host folder writable. It goes
// by mount, not by name: a rw mode from the user's config needs the report too.
func writesHost(cfg *config.Config, mode string) bool {
	return cfg.Modes[mode].Mount == "rw"
}

// report prints the findings to stderr and keeps them in a file. stdout is
// never used: under box exec it carries the agent's protocol. Under bb nobody
// watches stderr, so the file is where the report can be found afterwards.
// It returns the file's path, "" if nothing was found or saved.
func report(snap *sandbox.Snapshot, workdir, name string) string {
	findings, err := snap.Report()
	if err != nil || len(findings) == 0 {
		return ""
	}
	abs, _ := filepath.Abs(workdir)
	fmt.Fprintf(os.Stderr, "\nbox: агент изменил в %s файлы, которые выполняются на хосте — проверьте их перед запуском:\n", tilde(abs))
	writeFindings(os.Stderr, findings)
	path, err := saveReport(reportsDir(), workdir, name, findings, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, "box: предупреждение: отчёт не сохранён:", err)
		return ""
	}
	fmt.Fprintln(os.Stderr, "box: отчёт сохранён:", path)
	return path
}

func reportsDir() string { return filepath.Join(boxHome(), "logs", "reports") }

// writeFindings prints one finding per line. Paths are the agent's: control
// characters in a file name must not reach the terminal as is.
func writeFindings(w io.Writer, findings []sandbox.Finding) {
	for _, f := range findings {
		fmt.Fprintf(w, "  %-40s %s\n", printable(f.Path), printable(f.Reason))
	}
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// saveReport writes the findings to <dir>/<time>-<folder>.txt, readable only by
// the user, and returns the file's path.
func saveReport(dir, workdir, name string, findings []sandbox.Finding, now time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	pruneReports(dir, now)
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return "", err
	}
	base := strings.Trim(unsafeName.ReplaceAllString(filepath.Base(abs), "_"), "_.")
	if base == "" {
		base = "root"
	}
	path := filepath.Join(dir, now.Format("20060102-150405")+"-"+base+".txt")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		// Two bb threads in folders with the same name ended within one second.
		path = strings.TrimSuffix(path, ".txt") + "-" + unsafeName.ReplaceAllString(name, "_") + ".txt"
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if err != nil {
		return "", err
	}
	fmt.Fprintf(f, "время: %s\nпапка: %s\nпесочница: %s\n\nагент изменил файлы, которые выполняются на хосте — проверьте их перед запуском:\n",
		now.Format(time.RFC3339), abs, name)
	writeFindings(f, findings)
	if err := f.Close(); err != nil {
		return "", err
	}
	return path, nil
}

// reportKeep is how long a report stays: nothing else ever cleans the folder.
const reportKeep = 90 * 24 * time.Hour

// pruneReports removes reports older than reportKeep. A file it cannot remove
// stays: the report that is being written matters more.
func pruneReports(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > reportKeep {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// printable escapes control characters in a name the agent chose.
func printable(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f {
			fmt.Fprintf(&b, `\x%02x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
