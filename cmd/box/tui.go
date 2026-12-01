package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
)

// Lists for box setup: one choice with the arrows, or several with the space
// bar. The terminal goes into non-canonical mode through stty, like setEcho;
// Ctrl-C still interrupts and restores it.

// choice is a line of a list. A header is a group title, not selectable.
type choice struct {
	label, note string
	header      bool
}

var errCancelled = errors.New("прервано")

const (
	ansiBold  = "\x1b[1m"
	ansiDim   = "\x1b[2m"
	ansiGreen = "\x1b[32m"
	ansiReset = "\x1b[0m"
)

// pickOne returns the index of the chosen item, starting at cur.
func pickOne(title string, items []choice, cur int) (int, error) {
	on := make([]bool, len(items))
	err := runList(title, "↑↓ — выбрать, Enter — дальше", items, &cur, on, false)
	return cur, err
}

// pickMany returns which items are marked, starting with on.
func pickMany(title string, items []choice, on []bool) ([]bool, error) {
	on = append([]bool(nil), on...)
	cur := -1
	err := runList(title, "↑↓ — двигаться, пробел — отметить, Enter — дальше", items, &cur, on, true)
	return on, err
}

func runList(title, help string, items []choice, cur *int, on []bool, many bool) error {
	selectable := func(i int) bool { return i >= 0 && i < len(items) && !items[i].header }
	if !selectable(*cur) {
		*cur = -1
		for i := range items {
			if selectable(i) {
				*cur = i
				break
			}
		}
	}
	if *cur < 0 {
		return errors.New("выбирать не из чего")
	}
	restore, err := rawTerminal()
	if err != nil {
		return err
	}
	defer restore()

	fmt.Fprintf(os.Stderr, "%s%s%s  %s%s%s\n", ansiBold, title, ansiReset, ansiDim, help, ansiReset)
	// A line longer than the terminal wraps, and the list would be redrawn
	// over the wrong lines: notes are cut to the width.
	width := termWidth()
	labelWidth := 0
	for _, it := range items {
		if !it.header {
			labelWidth = max(labelWidth, len([]rune(it.label)))
		}
	}
	drawn := 0
	draw := func(done bool) {
		if drawn > 0 {
			fmt.Fprintf(os.Stderr, "\x1b[%dA", drawn)
		}
		drawn = 0
		for i, it := range items {
			if done && !it.header && !(many && on[i]) && !(!many && i == *cur) {
				continue // the answer stays on the screen without the rest
			}
			line := "\r\x1b[2K"
			if it.header {
				line += "  " + ansiDim + cut(it.label, width-3) + ansiReset
			} else {
				here := i == *cur && !done
				pointer, mark := "    ", ""
				if here {
					pointer = "  " + ansiBold + "❯" + ansiReset + " "
				}
				if many {
					mark = "[ ] "
					if on[i] {
						mark = ansiGreen + "[x]" + ansiReset + " "
					}
				}
				label := it.label + strings.Repeat(" ", labelWidth-len([]rune(it.label)))
				used := 4 + labelWidth // pointer and label
				if many {
					used += 4 // [x] and a space
				}
				if here {
					label = ansiBold + label + ansiReset
				}
				line += pointer + mark + label
				if room := width - used - 3; it.note != "" && room > 3 {
					line += "  " + ansiDim + cut(it.note, room) + ansiReset
				}
			}
			fmt.Fprintln(os.Stderr, line)
			drawn++
		}
		if done {
			// Lines of the list below the answer are left over: clear them.
			fmt.Fprint(os.Stderr, "\x1b[J")
		}
	}
	move := func(step int) {
		for i := *cur + step; i >= 0 && i < len(items); i += step {
			if selectable(i) {
				*cur = i
				return
			}
		}
	}
	draw(false)
	buf := make([]byte, 16)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil || n == 0 {
			return errCancelled
		}
		switch k := string(buf[:n]); k {
		case "\x1b[A", "\x1bOA", "k":
			move(-1)
		case "\x1b[B", "\x1bOB", "j":
			move(1)
		case " ", "x":
			if many {
				on[*cur] = !on[*cur]
			}
		case "\n", "\r":
			draw(true)
			return nil
		case "\x04", "q", "\x1b":
			draw(true)
			return errCancelled
		}
		draw(false)
	}
}

// cut shortens s to n characters, with an ellipsis.
func cut(s string, n int) string {
	r := []rune(s)
	if n < 1 || len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// termWidth is the terminal's width in columns, 80 if unknown.
func termWidth() int {
	cmd := exec.Command("stty", "size")
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	var rows, cols int
	if err != nil {
		return 80
	}
	if n, _ := fmt.Sscan(string(out), &rows, &cols); n != 2 || cols < 20 {
		return 80
	}
	return cols
}

// rawTerminal turns off line buffering and echo; the returned function brings
// the terminal back, also on Ctrl-C.
func rawTerminal() (func(), error) {
	save := exec.Command("stty", "-g")
	save.Stdin = os.Stdin
	saved, err := save.Output()
	if err != nil {
		return nil, fmt.Errorf("stty: %w", err)
	}
	stty := func(args ...string) {
		cmd := exec.Command("stty", args...)
		cmd.Stdin = os.Stdin
		_ = cmd.Run()
	}
	stty("-icanon", "-echo", "min", "1", "time", "0")
	fmt.Fprint(os.Stderr, "\x1b[?25l") // hide the cursor
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	done := make(chan struct{})
	restore := func() {
		stty(strings.TrimSpace(string(saved)))
		fmt.Fprint(os.Stderr, "\x1b[?25h")
	}
	go func() {
		select {
		case <-sig:
			restore()
			fmt.Fprintln(os.Stderr)
			os.Exit(130)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(sig)
		close(done)
		restore()
	}, nil
}
