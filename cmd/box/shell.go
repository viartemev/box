package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"box/internal/sandbox"
)

// shell opens bash in a running session sandbox: to look at what the agent
// did, or to run what it set up. The shell has the session's network and mounts.
func shell(args []string) error {
	if len(args) > 1 {
		return errors.New("использование: box shell [имя песочницы из box ps]")
	}
	name := ""
	if len(args) == 1 {
		name = args[0]
	}
	if name != "" && !sandbox.IsSession(name) {
		// Checked before msb: a typo should not wait for the sandbox list.
		return fmt.Errorf("%q — не песочница сессии (box-*); в машину — box machine exec", name)
	}
	stopped, running, err := sessionSandboxes()
	if err != nil {
		return err
	}
	name, err = pickShell(name, stopped, running)
	if err != nil {
		return err
	}
	cmd, err := sandbox.ShellCommand(name, isTerminal())
	if err != nil {
		return err
	}
	return cmd.Run()
}

// pickShell chooses the sandbox for box shell. Without a name it is the only
// running session. A stopped sandbox is refused: msb start boots it idle (the
// task does not run again), but only with its tokens in msb's environment, and
// box would have to hand fresh ones to a session that is over.
func pickShell(name string, stopped, running []string) (string, error) {
	if name == "" {
		switch len(running) {
		case 1:
			return running[0], nil
		case 0:
			return "", errors.New("нет идущих песочниц сессий (box ps)")
		}
		return "", fmt.Errorf("идут несколько сессий, укажите имя: box shell <имя>\n  %s", strings.Join(running, "\n  "))
	}
	if slices.Contains(running, name) {
		return name, nil
	}
	if slices.Contains(stopped, name) {
		return "", fmt.Errorf(`песочница %[1]s завершена, shell в неё нельзя.
  вывод:          box logs %[1]s
  забрать файлы:  msb cp %[1]s:/home/agent/work ./task-work`, name)
	}
	return "", fmt.Errorf("нет песочницы %s (box ps)", name)
}
