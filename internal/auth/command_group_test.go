//go:build unix

package auth

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// On timeout the whole process group goes, not only the script: the CLI it
// started must not keep running after box gave up on it.
func TestTokenCommandTimeoutKillsGroup(t *testing.T) {
	old := CommandTimeout
	CommandTimeout = 300 * time.Millisecond
	t.Cleanup(func() { CommandTimeout = old })
	pidFile := filepath.Join(t.TempDir(), "pid")
	_, err := runTokenCommand([]string{"sh", "-c", "sleep 30 & echo $! > " + pidFile + "; wait"})
	if err == nil || !strings.Contains(err.Error(), "не ответил за") {
		t.Fatalf("ошибка: %v", err)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("дочерний процесс %d жив после таймаута", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// stderr in an error is plain text of a few lines: no escape sequences that
// would drive the terminal, no screenful of a CLI's output.
func TestStderrNoteIsShortAndPlain(t *testing.T) {
	var b strings.Builder
	b.WriteString("\x1b[31merror\x1b[0m: login required\r\n")
	for i := range 50 {
		b.WriteString("line " + strconv.Itoa(i) + "\n")
	}
	note := stderrNote(b.String())
	if strings.ContainsAny(note, "\x1b\r") || !strings.Contains(note, "login required") {
		t.Errorf("управляющие символы: %q", note)
	}
	if n := strings.Count(note, "\n"); n > stderrLines+1 || !strings.HasSuffix(note, "…") {
		t.Errorf("строк %d: %q", n, note)
	}
	if long := stderrNote(strings.Repeat("я", 3000)); len(long) > stderrBytes+20 {
		t.Errorf("длина %d", len(long))
	}
}
