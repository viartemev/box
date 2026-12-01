package main

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"

	"box/internal/sandbox"
)

// clean removes session sandboxes that outlived their box process (kill -9, a
// crash, a reboot). bb machines are not touched: they are meant to stay.
//
// box clean state removes a project's volumes: what box keeps on this computer
// is removed by one command.
func clean(args []string) error {
	fs := flag.NewFlagSet("clean", flag.ContinueOnError)
	running := fs.Bool("running", false, "удалить и работающие песочницы сессий")
	if _, err := parseFlags(fs, args, 0); err != nil {
		return err
	}
	// A VM still booting is alive: `msb ls --running` called it stopped, and
	// box clean removed a session that had just started.
	stopped, alive, err := sessionSandboxes()
	if err != nil {
		return err
	}
	stopped = slices.DeleteFunc(stopped, func(name string) bool {
		if !isTaskSandbox(name) {
			return false
		}
		fmt.Printf("задача сохранена: %s (после восстановления: box clean session %s)\n", name, name)
		return true
	})
	if *running {
		stopped, alive = append(stopped, alive...), nil
	}
	var failed []string
	for _, name := range stopped {
		// Remove has printed why; the rest are still removed.
		if err := (&sandbox.Plan{Name: name}).Remove(); err != nil {
			failed = append(failed, name)
			continue
		}
		fmt.Println("удалена", name)
	}
	if len(stopped) == 0 {
		fmt.Println("песочниц для общей очистки нет")
	}
	if len(alive) > 0 {
		fmt.Printf("работают (возможно, это идущие сессии): %s\n  удалить и их: box clean --running\n", strings.Join(alive, ", "))
	}
	if len(failed) > 0 {
		return fmt.Errorf("не удалены песочницы: %s", strings.Join(failed, ", "))
	}
	return nil
}

// cleanState is box clean state <папка>|<том>|--all: --all is a value here, not a flag.
func cleanState(args []string) error {
	if len(args) != 1 {
		return errors.New("использование: box clean state <папка> | <том> | --all (список: box state ls)")
	}
	return stateRemove(args[0])
}
