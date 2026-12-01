package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"box/internal/sandbox"
)

func TestSaveReport(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "reports")
	now := time.Date(2026, 11, 17, 23, 5, 9, 0, time.UTC)
	findings := []sandbox.Finding{{Path: "Makefile", Reason: "сборка"}, {Path: "run.sh", Reason: "скрипт"}}

	path, err := saveReport(dir, "/tmp/my proj", "box-box-1", findings, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "20261117-230509-my_proj.txt"); path != want {
		t.Fatalf("путь %s, ждали %s", path, want)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"/tmp/my proj", "box-box-1", "Makefile", "run.sh"} {
		if !strings.Contains(string(data), s) {
			t.Errorf("в отчёте нет %q:\n%s", s, data)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("права файла %v, ждали 0600", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("права папки %v, ждали 0700", fi.Mode().Perm())
	}

	// Same folder name in the same second: a second file, not an overwrite.
	other, err := saveReport(dir, "/elsewhere/my proj", "box-box-2", findings, now)
	if err != nil {
		t.Fatal(err)
	}
	if other == path || !strings.HasSuffix(other, "-box-box-2.txt") {
		t.Fatalf("второй отчёт: %s", other)
	}
}

// Only a mode with a writable folder is snapshotted: ro and none modes need
// neither the report nor the nested .git list, so they skip the walk.
func TestSnapshotOnlyForWritableWorkdir(t *testing.T) {
	cfg := testConfig(t)
	dir := t.TempDir()
	for mode, want := range map[string]bool{"untrusted": false, "box": true, "task": false} {
		s := sandbox.Session{Mode: mode, Workdir: dir}
		snapshot(cfg, &s)
		if got := s.Snapshot != nil; got != want {
			t.Errorf("%s: снимок %v, ожидали %v", mode, got, want)
		}
	}
}

// The report follows the mount: rw gets it, ro and none don't.
func TestReportByMount(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := testConfig(t)
	for mode, want := range map[string]bool{"box": true, "ask": false, "untrusted": false, "task": false, "machine": false} {
		if got := writesHost(cfg, mode); got != want {
			t.Errorf("%s: отчёт %v, ожидалось %v", mode, got, want)
		}
	}
}

func TestSaveReportRemovesOldReports(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := filepath.Join(dir, "20200101-000000-old.txt")
	fresh := filepath.Join(dir, "20260101-000000-fresh.txt")
	other := filepath.Join(dir, "notes.md")
	for _, p := range []string{old, fresh, other} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(old, now.Add(-reportKeep-time.Hour), now.Add(-reportKeep-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := saveReport(dir, "/tmp/p", "box-box-1", []sandbox.Finding{{Path: "a", Reason: "b"}}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("старый отчёт остался")
	}
	for _, p := range []string{fresh, other} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("удалён лишний файл %s", p)
		}
	}
}
