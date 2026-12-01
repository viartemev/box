package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"box/internal/config"
	"box/internal/sandbox"
)

func TestJournalWriteAndRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "sessions.jsonl")
	at := time.Date(2026, 11, 18, 10, 0, 0, 0, time.Local)
	start := journalEntry{Event: eventStart, Time: at, Name: "box-box-1", Mode: "box", Agent: "claude", Dir: "/p/service"}
	end := start.ended(at.Add(12*time.Minute), nil, blocked{violations: 2, hosts: []string{"evil.example.com"}}, "/r.txt")
	for _, e := range []journalEntry{start, end} {
		if err := appendJournal(path, e, maxJournalSize); err != nil {
			t.Fatal(err)
		}
	}
	// A torn or hand-edited line must not hide the rest.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	f.WriteString("{oops\n")
	f.Close()

	got, err := readJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("событий %d, ждали 2: %+v", len(got), got)
	}
	e := got[1]
	if e.Event != eventEnd || e.Exit == nil || *e.Exit != 0 || e.Violations != 2 || e.Report != "/r.txt" ||
		!slices.Equal(e.Denied, []string{"evil.example.com"}) || e.Dir != "/p/service" || !e.Started.Equal(at) {
		t.Errorf("конец сессии прочитан не так: %+v", e)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("права журнала %v, ждали 0600", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Dir(path)); fi.Mode().Perm() != 0o700 {
		t.Errorf("права папки %v, ждали 0700", fi.Mode().Perm())
	}
}

func TestJournalRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.jsonl")
	e := journalEntry{Event: eventStart, Time: time.Now(), Mode: "untrusted"}
	for i := range 5 {
		e.Name = "box-ask-" + string(rune('a'+i))
		if err := appendJournal(path, e, 200); err != nil {
			t.Fatal(err)
		}
	}
	old, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal("нет .1 после переполнения:", err)
	}
	cur, _ := os.ReadFile(path)
	if !strings.Contains(string(old), "box-ask-a") || strings.Contains(string(cur), "box-ask-a") || !strings.Contains(string(cur), "box-ask-e") {
		t.Errorf(".1:\n%s\nтекущий:\n%s", old, cur)
	}
	got, err := readJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	// One previous file is kept: the oldest events are gone, the order holds.
	var names []string
	for _, e := range got {
		names = append(names, e.Name)
	}
	if len(names) < 2 || names[len(names)-1] != "box-ask-e" || !slices.IsSorted(names) {
		t.Errorf("после ротации: %v", names)
	}
}

// Another box rotated the journal between this one's open and its check: the
// path is gone for a moment. That is a retry, not a failed write.
func TestJournalRotatedByOther(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.jsonl")
	os.WriteFile(path, []byte("{}\n"), 0o600)
	calls := 0
	statJournal = func(p string) (os.FileInfo, error) {
		if calls++; calls == 1 {
			os.Rename(p, p+".1")
		}
		return os.Stat(p)
	}
	t.Cleanup(func() { statJournal = os.Stat })
	if err := appendJournal(path, journalEntry{Event: eventStart, Name: "box-ask-x"}, 1<<20); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "box-ask-x") {
		t.Errorf("строка не в новом журнале: %q", data)
	}
}

func TestJournalEnded(t *testing.T) {
	exitErr := exec.Command("sh", "-c", "exit 3").Run()
	for _, tc := range []struct {
		err     error
		code    int
		wantErr bool
	}{
		{nil, 0, false},
		{exitErr, 3, false},
		// Killed by a signal: 128+signal, the code box itself exits with, not -1.
		{exec.Command("sh", "-c", "kill -TERM $$").Run(), 143, false},
		{errors.New("msb не найден"), -1, true},
	} {
		e := journalEntry{Event: eventStart, Name: "box-box-1"}.ended(time.Now(), tc.err, blocked{}, "")
		if e.Exit == nil || *e.Exit != tc.code || (e.Error != "") != tc.wantErr {
			t.Errorf("%v: exit %v, error %q", tc.err, e.Exit, e.Error)
		}
	}
}

func TestSessionEntry(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	prompt := "почини флаки-тест\n" + strings.Repeat("я", 200)
	e := sessionEntry(cfg, "box-task-1", sandbox.Session{Mode: "task", Agent: "claude", Repo: "g/p", Prompt: prompt, Docker: true})
	if strings.Contains(e.Task, "\n") || len([]rune(e.Task)) != taskExcerpt+1 || !strings.HasPrefix(e.Task, "почини флаки-тест я") {
		t.Errorf("текст задачи: %q", e.Task)
	}
	// GitLab приходит из профиля: проверяем на встроенных.
	for _, svc := range []string{"goproxy", cfg.Agents["claude"].LLM, "dockerhub"} {
		if !slices.Contains(e.Services, svc) {
			t.Errorf("нет сервиса %s: %v", svc, e.Services)
		}
	}
	if e.Dir != "" || e.Exec {
		t.Errorf("task: %+v", e)
	}
	e = sessionEntry(cfg, "box-box-2", sandbox.Session{Mode: "box", Agent: "claude", Workdir: ".", Bare: true})
	if wd, _ := os.Getwd(); e.Dir != wd || !e.Exec {
		t.Errorf("exec: %+v", e)
	}
}

// The journal records the services the sandbox got, a project profile's included.
func TestSessionEntryProfileServices(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	s := sandbox.Session{Mode: "box", Agent: "claude", Name: "box-box-1", Workdir: project, Services: []string{"npm"}}
	e := sessionEntry(cfg, s.Name, s)
	if !slices.Contains(e.Services, "npm") {
		t.Errorf("сервис профиля не записан: %v", e.Services)
	}
	if e.Dir != project {
		t.Errorf("папка %s, ждали проект %s", e.Dir, project)
	}
}

func watched(r taskResult, at time.Time) journalEntry {
	return journalEntry{Event: eventEnd, Time: at, Name: r.Name, Outcome: r.State, MR: r.MR}
}

func TestHistory(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	at := func(h, m int) time.Time { return time.Date(2026, 11, 18, h, m, 0, 0, time.Local) }
	code := func(n int) *int { return &n }
	work := journalEntry{Event: eventStart, Time: at(9, 0), Name: "box-box-1", Mode: "box", Agent: "claude", Dir: "/Users/me/Projects/service", Docker: true}
	workEnd := work.ended(at(10, 5), nil, blocked{violations: 1, hosts: []string{"a.com", "b.com", "c.com", "d.com"}}, "/r.txt")
	events := []journalEntry{
		{Event: eventStart, Time: at(8, 0), Name: "box-machine-x", Mode: "machine", Agent: "claude,codex"},
		work,
		{Event: eventStart, Time: at(9, 30), Name: "box-task-2", Mode: "task", Agent: "codex", Repo: "g/p", Detached: true},
		workEnd,
		{Event: eventStart, Time: at(11, 0), Name: "box-ask-3", Mode: "untrusted", Agent: "pi", Dir: "/srv/x"},
		{Event: eventEnd, Time: at(12, 0), Name: "box-machine-x", Mode: "machine"},
		{Event: eventStart, Time: at(13, 0), Name: "box-machine-x", Mode: "machine", Agent: "claude,codex"},
		// The start went away with the rotated file.
		{Event: eventEnd, Time: at(14, 1), Name: "box-ask-9", Mode: "untrusted", Agent: "pi", Started: &[]time.Time{at(14, 0)}[0], Exit: code(130)},
		// A background task: its end carries the outcome and the MR.
		{Event: eventStart, Time: at(15, 0), Name: "box-task-5", Mode: "task", Agent: "codex", Repo: "g/q", Detached: true},
		watched(taskResult{Name: "box-task-5", State: taskDone, MR: "https://h/g/q/-/merge_requests/7"}, at(15, 40)),
		{Event: eventStart, Time: at(16, 0), Name: "box-ask-6", Mode: "ask", Agent: "codex", Dir: "/srv/y", Detached: true},
		watched(taskResult{Name: "box-ask-6", State: answerReady}, at(16, 1)),
	}
	rows := sessions(events)
	if len(rows) != 8 {
		t.Fatalf("сессий %d, ждали 8: %+v", len(rows), rows)
	}

	var out bytes.Buffer
	printHistory(&out, rows, 20, "/Users/me")
	text := out.String()
	for _, want := range []string{
		"2026-11-18 08:00  4ч00м  machine ",
		"удалена",
		"box+docker",
		"~/Projects/service",
		"1ч05м",
		"код 0, есть отчёт",
		"подмен 1; имён 4: a.com, b.com, c.com, …",
		"g/p",
		"в фоне или прервана",
		"идёт или прервана",
		"машина не удалена",
		"код 130",
		"40м ",
		"готово: https://h/g/q/-/merge_requests/7",
		"ответ готов",
		filepath.Join("/Users/me", ".box", "logs", "sessions.jsonl"),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("в выводе нет %q:\n%s", want, text)
		}
	}

	out.Reset()
	printHistory(&out, rows, 3, "/Users/me")
	if strings.Contains(out.String(), "box+docker") || !strings.Contains(out.String(), "код 130") {
		t.Errorf("-n 2:\n%s", out.String())
	}

	out.Reset()
	printHistory(&out, nil, 20, "/Users/me")
	if !strings.Contains(out.String(), "сессий в журнале нет") {
		t.Errorf("пустой журнал:\n%s", out.String())
	}
}
