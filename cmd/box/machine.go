package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"box/internal/config"
	"box/internal/dns"
	"box/internal/sandbox"
)

const machineUsage = `box machine — долгоживущие VM для плагинов (например, box-bb для bb); руками обычно не нужно

  box machine up <имя> --proxy-port N   поднять VM машины (или запустить остановленную); имя — box-machine-<a-z0-9>
  box machine exec <имя> -- <команда>   команда в VM от пользователя agent; stdin и вывод — через pipes
  box machine stop <имя>                остановить VM машины (диск остаётся; box machine up запустит её
                                        снова со свежими токенами)
  box machine rm <имя>                  удалить VM машины
  box machine ls                        список VM машин

Из VM есть только сервисы режима machine, LLM всех агентов и порт прокси плагина на хосте.
`

var machineCommands = []command{
	{name: "up", run: machineUp},
	{name: "exec", run: func(args []string) error {
		if len(args) < 3 || args[1] != "--" {
			return errors.New("использование: box machine exec <имя> -- <команда>")
		}
		cmd, err := sandbox.ExecCommand(args[0], args[2:])
		if err != nil {
			return err
		}
		return cmd.Run()
	}},
	{name: "stop", run: oneName("box machine stop <имя>", func(n string) error { return machineStopOrRemove("stop", n) })},
	{name: "rm", run: oneName("box machine rm <имя>", func(n string) error { return machineStopOrRemove("rm", n) })},
	{name: "ls", run: noArgs(func() error {
		names, err := sandbox.Machines()
		for _, n := range names {
			fmt.Println(n)
		}
		return err
	})},
}

// machineStopOrRemove is idempotent, as the plugin needs: bb retries both until they
// succeed, so a machine already stopped or gone is not an error, and a failed
// msb is.
func machineStopOrRemove(op, name string) error {
	if err := sandbox.CheckMachineName(name); err != nil {
		return err
	}
	state, err := sandbox.MachineState(name)
	if err != nil {
		return err
	}
	switch {
	case op == "stop" && state == "running":
		return sandbox.StopMachine(name)
	case op == "rm" && state != "":
		if err := (&sandbox.Plan{Name: name}).Remove(); err != nil {
			return err
		}
		journal(journalEntry{Event: eventEnd, Time: now(), Name: name, Mode: "machine"})
	}
	return nil
}

func machineUp(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("machine up", flag.ContinueOnError)
	port := fs.Int("proxy-port", 0, "порт прокси плагина на хосте")
	name, err := nameAndFlags(fs, args, "box machine up <имя> --proxy-port N")
	if err != nil {
		return err
	}
	if err := sandbox.CheckMachineName(name); err != nil {
		return err
	}
	state, err := sandbox.MachineState(name)
	if err != nil {
		return err
	}
	if state == "running" {
		// The machine keeps the tokens it started with: say if its GitLab token
		// is about to run out (rotation waits while machines run).
		for _, w := range expiringPATs(cfg, kcStore{}, time.Now()) {
			fmt.Fprintln(os.Stderr, w)
		}
		return nil
	}
	m := sandbox.Machine{Name: name, ProxyPort: *port}
	secrets, err := prepareMachine(cfg, &m)
	if err != nil {
		return err
	}
	if m.Policy, err = machinePolicy(cfg); err != nil {
		return err
	}
	plan, err := sandbox.BuildMachine(cfg, m, secrets)
	if err != nil {
		return err
	}
	if state == "stopped" {
		err = plan.StartMachine()
	} else {
		var cmd *exec.Cmd
		if cmd, err = plan.Command(); err != nil {
			return err
		}
		cmd.Stdin, cmd.Stdout = nil, os.Stderr // stdout of `msb run -d` is the sandbox name
		err = cmd.Run()
	}
	if err != nil {
		return err
	}
	// What runs inside a machine is not seen by box: the journal has its up and rm.
	journal(machineEntry(cfg, name))
	return nil
}

func machineEntry(cfg *config.Config, name string) journalEntry {
	e := journalEntry{Event: eventStart, Time: now(), Name: name, Mode: "machine", Agent: strings.Join(cfg.Machine.Agents, ",")}
	e.Services, _ = cfg.MachineServices()
	return e
}

// prepareMachine is prepare for a machine: every agent may run there, so each
// login is refreshed when it exists and skipped when it does not.
func prepareMachine(cfg *config.Config, m *sandbox.Machine) (sandbox.Secrets, error) {
	if err := dns.EnsureCurrent(cfg); err != nil {
		return nil, fmt.Errorf("DNS-резолвер: %w (box setup)", err)
	}
	rotateGitLab(cfg)
	warnStaleImage(cfg, cfg.Machine.Image)
	names, err := cfg.MachineServices()
	if err != nil {
		return nil, err
	}
	warnEnvironment(cfg, names)
	// bb picks the agent per thread, and box does not know which: say up front
	// which agents of the machine will fail at their LLM.
	for _, a := range cfg.Machine.Agents {
		if !loginState(cfg, a).ready {
			sec := cfg.Services[cfg.Agents[a].LLM].Secret
			fmt.Fprintf(os.Stderr, "box: в машине у агента %s нет входа — его треды не дойдут до LLM: box login %s\n", a, sec)
		}
	}
	return authSecrets(cfg, names, func(string) bool { return false }, &m.Env, kcStore{})
}
