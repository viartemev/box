package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"box/internal/config"
)

// MachineState is "running", "stopped" or "" when no such sandbox exists.
func MachineState(name string) (string, error) {
	msb, err := Msb()
	if err != nil {
		return "", err
	}
	list := func(extra ...string) ([]string, error) {
		out, err := exec.Command(msb, append([]string{"ls", "-q"}, extra...)...).Output()
		return strings.Fields(string(out)), err
	}
	running, err := list("--running")
	if err != nil {
		return "", err
	}
	if slices.Contains(running, name) {
		return "running", nil
	}
	all, err := list()
	if err != nil {
		return "", err
	}
	if slices.Contains(all, name) {
		return "stopped", nil
	}
	return "", nil
}

// Machines lists bb machine VMs, running or stopped.
func Machines() ([]string, error) {
	msb, err := Msb()
	if err != nil {
		return nil, err
	}
	out, err := exec.Command(msb, "ls", "-q").Output()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Fields(string(out)) {
		if strings.HasPrefix(n, MachinePrefix) {
			names = append(names, n)
		}
	}
	return names, nil
}

// Leftovers lists session sandboxes (box-*, bb machines excluded), stopped and running.
func Leftovers() (stopped, running []string, err error) {
	msb, err := Msb()
	if err != nil {
		return nil, nil, err
	}
	list := func(extra ...string) ([]string, error) {
		out, err := exec.Command(msb, append([]string{"ls", "-q"}, extra...)...).Output()
		return strings.Fields(string(out)), err
	}
	all, err := list()
	if err != nil {
		return nil, nil, err
	}
	up, err := list("--running")
	if err != nil {
		return nil, nil, err
	}
	stopped, running = splitSessions(all, up)
	return stopped, running, nil
}

// IsSession reports whether name is a session sandbox: box-*, but not a bb machine.
func IsSession(name string) bool {
	return strings.HasPrefix(name, "box-") && !strings.HasPrefix(name, MachinePrefix)
}

func splitSessions(all, up []string) (stopped, running []string) {
	for _, name := range all {
		switch {
		case !IsSession(name):
		case slices.Contains(up, name):
			running = append(running, name)
		default:
			stopped = append(stopped, name)
		}
	}
	return stopped, running
}

// StartMachine boots a stopped machine. msb reads secrets from its environment
// at start time, so the plan's fresh tokens go in again.
func (p *Plan) StartMachine() error {
	msb, err := Msb()
	if err != nil {
		return err
	}
	cmd := exec.Command(msb, "start", p.Name)
	cmd.Env = append(os.Environ(), p.Env...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	return cmd.Run()
}

// StopMachine stops a running machine and keeps its disk: StartMachine boots
// it again with fresh tokens.
func StopMachine(name string) error {
	msb, err := Msb()
	if err != nil {
		return err
	}
	out, err := exec.Command(msb, "stop", name).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		return fmt.Errorf("машина %s не остановлена: %w", name, err)
	}
	return nil
}

// ExecCommand runs argv in a machine as the agent user over plain pipes.
// The caller is bb's machine bootstrap: argv and stdin come from bb, output goes back to it.
func ExecCommand(name string, argv []string) (*exec.Cmd, error) {
	if err := CheckMachineName(name); err != nil {
		return nil, err
	}
	msb, err := Msb()
	if err != nil {
		return nil, err
	}
	args := append([]string{"exec", "-u", "agent", "--no-tty", name, "--"}, argv...)
	cmd := exec.Command(msb, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd, nil
}

// ShellArgs are the msb arguments for an interactive shell in a session
// sandbox, as the agent user, in the session's working directory. Not a login
// shell: Debian's /etc/profile resets PATH and drops Go and box tools.
func ShellArgs(name string, tty bool) []string {
	ttyFlag := "--no-tty"
	if tty {
		ttyFlag = "-t"
	}
	return []string{"exec", ttyFlag, "-u", "agent", name, "--", "bash"}
}

// ShellCommand opens a shell in a running session sandbox with inherited stdio.
func ShellCommand(name string, tty bool) (*exec.Cmd, error) {
	if !IsSession(name) {
		return nil, fmt.Errorf("%q — не песочница сессии (box-*); в машину — box machine exec", name)
	}
	msb, err := Msb()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(msb, ShellArgs(name, tty)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd, nil
}

// MachinePrefix starts the name of every machine VM. It also starts with
// "box-", so GitLab token rotation waits while machines are running.
const MachinePrefix = "box-machine-"

var machineName = regexp.MustCompile(`^` + MachinePrefix + `[a-z0-9]{1,40}$`)

// CheckMachineName refuses names outside box-machine-*: box machine must never touch other sandboxes.
func CheckMachineName(name string) error {
	if !machineName.MatchString(name) {
		return fmt.Errorf("имя машины должно быть %s<a-z0-9>: %q", MachinePrefix, name)
	}
	return nil
}

// Machine is a long-lived VM that runs a plugin's host daemon and agents (bb, for box-bb).
type Machine struct {
	Name string
	// ProxyPort is the host port of the plugin proxy to its server: the VM's
	// only way to the host. The bb server itself must stay unreachable — its
	// local API is unauthenticated and can run commands on the host.
	ProxyPort int
	// Env holds extra non-secret VM variables, e.g. Codex account claims.
	Env []string
	// Policy is the rules proxy of machines (internal/machinepolicy); nil when no
	// service of the machines has rules.
	Policy *PolicyProxy
}

// BuildMachine returns the msb command that boots a bb machine in the background.
// The daemon is installed and started later through msb exec, by bb itself.
func BuildMachine(cfg *config.Config, m Machine, secrets Secrets) (*Plan, error) {
	if err := CheckMachineName(m.Name); err != nil {
		return nil, err
	}
	if m.ProxyPort <= 0 || m.ProxyPort > 65535 {
		return nil, fmt.Errorf("неверный порт прокси bb: %d", m.ProxyPort)
	}
	if cfg.Machine.Image == "" {
		return nil, errors.New("не задан machine.image")
	}
	names, err := cfg.MachineServices()
	if err != nil {
		return nil, err
	}
	net, env, err := network(cfg, cfg.Resources.CPUs, cfg.Resources.Memory, names, cfg.Modes["machine"], secrets, func(string) bool { return false }, m.Policy)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(env, func(e string) bool { return !strings.HasPrefix(e, PolicyPasswordEnv+"=") }) {
		return nil, fmt.Errorf("нет ни одного токена LLM: box login <секрет> (%s)", strings.Join(llmSecrets(cfg, cfg.Machine.Agents), ", "))
	}
	if err := refuseSecrets(env, m.Env); err != nil {
		return nil, err
	}
	args := append([]string{"run", "--name", m.Name, "-d"}, net...)
	// Only the proxy port on the host: "host" is msb's host gateway (host.microsandbox.internal).
	args = append(args, "--net-rule", fmt.Sprintf("allow@host:tcp:%d", m.ProxyPort))
	for _, e := range m.Env {
		args = append(args, "-e", e)
	}
	args = append(args, "-w", "/home/agent", "-e", "BOX_MODE=machine", "-e", "BOX_MOUNT=none")
	agentArgs, err := agentEnv(cfg, cfg.Machine.Agents, env)
	if err != nil {
		return nil, err
	}
	args = append(args, agentArgs...)
	mcp, err := mcpEnv(cfg, cfg.Machine.Agents, names, env)
	if err != nil {
		return nil, err
	}
	args = append(args, mcp...)
	gitArgs, err := gitEnv(cfg, names)
	if err != nil {
		return nil, err
	}
	args = append(args, gitArgs...)
	// A machine outlives sessions and runs many threads at once: no shared cache volume.
	args = append(args, goEnv(cfg, names, "")...)
	args = append(args, toolchainEnv(cfg, names, nil)...)
	args = append(args, imageArgs(cfg.Machine.Image)...)
	// box-entry runs the image hooks (Codex login file, git over HTTPS) and keeps the VM up.
	args = append(args, "sleep", "infinity")
	return &Plan{Name: m.Name, Args: args, Env: env}, nil
}

// llmSecrets are the secrets of the agents' LLM services, for error messages.
func llmSecrets(cfg *config.Config, agents []string) []string {
	var out []string
	for _, n := range agents {
		if sec := cfg.Services[cfg.Agents[n].LLM].Secret; sec != "" && !slices.Contains(out, sec) {
			out = append(out, sec)
		}
	}
	return out
}
