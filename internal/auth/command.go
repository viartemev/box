package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// CommandTimeout bounds a token command: a CLI that waits for a login prompt
// must not hang the session start.
var CommandTimeout = 30 * time.Second

// runTokenCommand runs argv on the host as the user, without a shell, and
// returns the token it prints: one line, surrounding spaces trimmed. stdin is
// empty, so a CLI that asks for input fails at once instead of waiting. The
// output is never put into an error: it is the token.
func runTokenCommand(argv []string) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", errors.New("token_command пуст")
	}
	ctx, cancel := context.WithTimeout(context.Background(), CommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	ownGroup(cmd)
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = 64<<10, 4<<10
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A child that keeps the pipes open (a helper daemon) must not outlive the timeout.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	name := argv[0]
	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("%s не ответил за %s%s", name, CommandTimeout, stderrNote(stderr.String()))
	case errors.Is(err, exec.ErrNotFound):
		return "", fmt.Errorf("на хосте нет команды %s (token_command)", name)
	case err != nil:
		return "", fmt.Errorf("%s: %v%s", name, err, stderrNote(stderr.String()))
	case stdout.over:
		return "", fmt.Errorf("%s вывел слишком много: ждём один токен", name)
	}
	token := strings.TrimSpace(stdout.String())
	switch {
	case token == "":
		return "", fmt.Errorf("%s ничего не вывел%s", name, stderrNote(stderr.String()))
	case strings.ContainsAny(token, "\r\n"):
		return "", fmt.Errorf("%s вывел несколько строк, а нужна одна — токен", name)
	}
	return token, nil
}

// Bounds of the command's stderr shown in an error.
const (
	stderrLines = 10
	stderrBytes = 1000
)

// stderrNote is the command's stderr for an error message: printable text
// only (escape sequences of a CLI's spinner or colours would drive the
// terminal), at most a few lines.
func stderrNote(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r':
			return '\n'
		case unicode.IsControl(r) || r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	cut := len(lines) > stderrLines
	if cut {
		lines = lines[:stderrLines]
	}
	out := strings.Join(lines, "\n  ")
	if len(out) > stderrBytes {
		out = strings.ToValidUTF8(out[:stderrBytes], "")
		cut = true
	}
	if cut {
		out += "\n  …"
	}
	return ":\n  " + out
}

// limitedBuffer keeps the first limit bytes and notes that more came. It
// still accepts the rest: a command blocked on a full pipe would hang. The
// buffer is a field, not embedded: io.Copy would use its ReadFrom and skip Write.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); len(p) > room {
		b.over = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string { return b.buf.String() }
