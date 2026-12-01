// Package sandbox turns a box session into a microsandbox (msb) invocation.
//
// Every security setting from ADR-002 is applied here unconditionally: no
// network except the mode's services, TLS interception, secrets substituted
// only into listed headers of their own host, DNS through the local resolver,
// and .git mounted read-only over a writable working copy.
package sandbox

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"box/internal/config"
)

// Agent user inside the images; mounts are presented as owned by it.
const agentUID = 1000

// Workdir inside the VM.
const GuestWork = "/work"

type Session struct {
	Mode    string
	Agent   string
	Workdir string // host directory for ro/rw modes
	Repo    string // GitLab project path for task mode
	// Prompt in task mode is the user's text, box-task builds the agent's prompt
	// from it. In a mode with a folder it is a question (box ask "вопрос"): the
	// agent answers it once through its task_command and the session ends.
	Prompt string
	Args   []string // extra arguments for the agent command
	Docker bool
	// Detach: the session runs in the background (box task -d, box ask -d), in
	// a box process of its own, with a log file for a terminal.
	Detach bool
	Name   string
	// SamePath mounts the working copy at its host path instead of /work.
	// bb passes host paths to the agent (cwd, worktree), so they must resolve in the VM.
	SamePath bool
	// NoTTY runs the agent over plain pipes: bb talks to it over stdio.
	NoTTY bool
	// Bare runs only the agent binary with Args, without box's default flags:
	// the caller (bb) passes its own.
	Bare bool
	// Env holds extra non-secret VM variables (KEY=value), e.g. Codex account claims.
	Env []string
	// GoCache is the msb volume for GOCACHE and GOMODCACHE (see AcquireGoCache);
	// empty means the build cache lives and dies with the VM.
	GoCache string
	// Snapshot of Workdir taken before Build in rw mode (TakeSnapshot): the
	// nested .git to mount read-only come from it, and the report after the
	// session compares against it. nil means Build walks the folder itself.
	Snapshot *Snapshot
	// DockerCache is the project's msb volume for /var/lib/docker (see
	// AcquireDocker): images and layers stay for the next session. Empty: the
	// Docker disk lives and dies with the VM. task never gets one.
	DockerCache string
	// State is the msb volume with the agent's session history (see
	// AcquireState). It is attached only in modes with a working directory:
	// task and bb machines always start clean. Empty: a fresh session.
	State string
	// Services are added to the mode's by a project profile.
	Services []string
	// CPUs and Memory override cfg.Resources for this session (--cpus, --memory,
	// project profiles). Zero/empty falls back to cfg.Resources in Build.
	CPUs   int
	Memory string
	// Mounts are extra host folders (--mount, project profiles).
	Mounts []Mount
	// ToolchainCaches maps a toolchain to its cache volume (see AcquireCache).
	// Ask sessions get none: they leave nothing behind.
	ToolchainCaches map[string]string
	// Ports are forwarded from host loopback into the VM (ask and box only).
	Ports []Port
	// Policy is box's proxy for rules by method and path (internal/policy); nil
	// when no service of the session has rules.
	Policy *PolicyProxy
	// Task mode only, see CheckTask.
	Issue   int           // GitLab issue of Repo, read by box-task in the VM
	Jira    string        // Jira issue key, read by box-task from the jira service
	MR      int           // MR of Repo whose branch the agent updates instead of a new MR
	Branch  string        // branch name instead of agent/<time>
	Timeout time.Duration // limit for the whole VM; the agent gets less (AgentTimeout)
}

// PolicyProxy tells msb how to reach box's rules proxy.
type PolicyProxy struct {
	// Addr is 127.0.0.1:<port>: msb dials the proxy from the host side.
	Addr string
	// CACert is the proxy's CA. msb trusts it only for the hosts with rules.
	CACert string
	// Password goes to msb through its environment, like the secrets.
	Password string
}

// PolicyPasswordEnv is the msb environment variable with the proxy password.
const PolicyPasswordEnv = "BOX_POLICY_PASSWORD"

// Plan is a ready-to-run msb command. Env holds real secret values: it is
// passed only to the msb process, never into the VM.
type Plan struct {
	Name string
	Args []string
	Env  []string
	// KeepOnFailure leaves the sandbox in place when the session fails: in task
	// mode the only copy of the agent's work is inside the VM (unless box-task
	// reports that it is already in an MR, see sessionEnd in cmd/box).
	KeepOnFailure bool
}

// Remove deletes the sandbox after the session: a named msb sandbox is kept
// stopped, with its disk, until removed. A failure is also printed: callers
// that ignore it leave the user a sandbox they did not know about.
func (p *Plan) Remove() error {
	msb, err := Msb()
	if err == nil {
		var out []byte
		out, err = removeCommand(msb, p.Name).CombinedOutput()
		if err != nil {
			if msg := strings.TrimSpace(string(out)); msg != "" {
				err = fmt.Errorf("%w: %s", err, msg)
			}
		}
	}
	if err != nil {
		err = fmt.Errorf("песочница %s не удалена (%v): уберите её сами, msb rm -f %s", p.Name, err, p.Name)
		fmt.Fprintln(os.Stderr, "box: предупреждение:", err)
	}
	return err
}

// removeCommand is msb rm in a process group of its own: Ctrl-C in the
// terminal goes to the whole foreground group, and the extra press after
// quitting the agent killed the removal half-way.
func removeCommand(msb, name string) *exec.Cmd {
	cmd := exec.Command(msb, "rm", "-f", "-q", name)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// Secrets resolves a secret name to its value; keychain.Get in production.
type Secrets func(name string) (string, error)

// Check refuses a session that cannot start, from its arguments and the config
// alone. Callers run it before preparing the host: that refreshes DNS and
// tokens, asks for a login and may build the agent's image for minutes, and a
// forgotten --repo must not wait for all that. Build runs it again, so no
// session skips it.
func Check(cfg *config.Config, s Session) error {
	mode, ok := cfg.Modes[s.Mode]
	if !ok {
		return fmt.Errorf("нет режима %q", s.Mode)
	}
	if _, ok := cfg.Agents[s.Agent]; !ok {
		return fmt.Errorf("нет агента %q (есть: %s)", s.Agent, strings.Join(slices.Sorted(maps.Keys(cfg.Agents)), ", "))
	}
	if s.Mode == "task" {
		if err := CheckTask(cfg, s); err != nil {
			return err
		}
	} else if s.Prompt != "" {
		if mode.Mount == "none" {
			return fmt.Errorf("в режиме %s нет папки для вопроса", s.Mode)
		}
		if !slices.Contains(cfg.Agents[s.Agent].TaskCommand, "{prompt}") {
			return fmt.Errorf("агент %s не умеет отвечать на вопрос: нет task_command с {prompt} (box agents)", s.Agent)
		}
		if len(s.Args) > 0 {
			return errors.New("вопрос уходит агенту через его task_command: аргументы после -- не передаются")
		}
	}
	if s.CPUs != 0 {
		if err := config.CheckCPUs(s.CPUs); err != nil {
			return fmt.Errorf("--cpus: %w", err)
		}
	}
	if s.Memory != "" {
		if err := config.CheckSize(s.Memory); err != nil {
			return fmt.Errorf("--memory: %w", err)
		}
	}
	work := ""
	if mode.Mount == "ro" || mode.Mount == "rw" {
		abs, err := hostWorkdir(s.Workdir)
		if err != nil {
			return err
		}
		work = GuestWork
		if s.SamePath {
			work = abs
		}
	}
	_, err := checkMounts(s.Mounts, mode.Mount, work)
	return err
}

func Build(cfg *config.Config, s Session, secrets Secrets) (*Plan, error) {
	if err := Check(cfg, s); err != nil {
		return nil, err
	}
	mode, agent := cfg.Modes[s.Mode], cfg.Agents[s.Agent]
	names, err := SessionServices(cfg, s)
	if err != nil {
		return nil, err
	}

	if s.Name == "" {
		s.Name = SessionName(s.Mode)
	}
	args := []string{"run", "--name", s.Name}
	// A task from Jira cannot start without the Jira token: the agent would get an empty task.
	required := func(name string) bool {
		return agent.Requires(name) || (s.Jira != "" && cfg.Services[name].Kind == "jira")
	}
	cpus, mem := cfg.Resources.CPUs, cfg.Resources.Memory
	if s.CPUs != 0 {
		cpus = s.CPUs
	}
	if s.Memory != "" {
		mem = s.Memory
	}
	net, env, err := network(cfg, cpus, mem, names, mode, secrets, required, s.Policy)
	if err != nil {
		return nil, err
	}
	if err := refuseSecrets(env, s.Env); err != nil {
		return nil, err
	}
	// The task's text (BOX_PROMPT) and the agent's arguments reach the VM as is too.
	if containsSecret(s.Prompt, env) || slices.ContainsFunc(s.Args, func(a string) bool { return containsSecret(a, env) }) {
		return nil, errors.New("в тексте задачи или аргументах агента настоящий секрет: в VM они попадают как есть")
	}
	args = append(args, net...)
	if len(s.Ports) > 0 {
		// A task runs unattended: nobody is there to open the service.
		if mode.Mount == "none" {
			return nil, fmt.Errorf("--port работает только в сессиях с папкой, не в режиме %s", s.Mode)
		}
		args = append(args, portArgs(s.Ports)...)
		var ports []string
		for _, p := range s.Ports {
			ports = append(ports, fmt.Sprintf("127.0.0.1:%d->%d", p.Host, p.Guest))
		}
		args = append(args, "-e", "BOX_PORTS="+strings.Join(ports, ","))
	}
	for _, e := range s.Env {
		args = append(args, "-e", e)
	}

	if s.NoTTY {
		args = append(args, "--no-tty")
	}
	work := ""
	switch {
	case mode.Mount == "ro" || mode.Mount == "rw":
		mounts, guest, err := workdirMounts(s.Workdir, mode.Mount, s.SamePath, s.Snapshot)
		if err != nil {
			return nil, err
		}
		args = append(args, mounts...)
		args = append(args, "-w", guest)
		if s.State != "" && len(agent.State) > 0 {
			args = append(args, stateArgs(s.State, agent.State)...)
		}
		work = guest
	case mode.Mount == "none":
		args = append(args, "-w", "/home/agent")
	}
	extra, err := extraMounts(s.Mounts, mode.Mount, work)
	if err != nil {
		return nil, err
	}
	args = append(args, extra...)

	if s.Docker {
		disk := "/var/lib/docker:kind=disk,size=" + cfg.Resources.DockerDisk
		if s.DockerCache != "" && mode.Mount != "none" {
			args = append(args, "--mount-named", s.DockerCache+":"+disk)
		} else {
			args = append(args, "--mount-owned", disk)
		}
		args = append(args, "-e", "BOX_DOCKER=1")
	}
	// The image hook describes the mode to the agent by its mount, not its name:
	// a mode from the user's config gets the same text as the built-in one.
	args = append(args,
		"-e", "BOX_MODE="+s.Mode,
		"-e", "BOX_MOUNT="+mode.Mount,
		"-e", "BOX_AGENT="+s.Agent,
	)
	if mode.ReadOnly {
		args = append(args, "-e", "BOX_READ_ONLY=1")
	}
	agentArgs, err := agentEnv(cfg, []string{s.Agent}, env)
	if err != nil {
		return nil, err
	}
	args = append(args, agentArgs...)
	// MCP over HTTP is POST: read-only would refuse every call, so no servers there.
	if !mode.ReadOnly {
		mcp, err := mcpEnv(cfg, []string{s.Agent}, names, env)
		if err != nil {
			return nil, err
		}
		args = append(args, mcp...)
	}
	gitArgs, err := gitEnv(cfg, names)
	if err != nil {
		return nil, err
	}
	args = append(args, gitArgs...)
	args = append(args, goEnv(cfg, names, s.GoCache)...)
	caches := s.ToolchainCaches
	if s.Mode == "untrusted" {
		caches = nil
	}
	args = append(args, toolchainEnv(cfg, names, caches)...)
	if s.Mode == "task" {
		if err := CheckTask(cfg, s); err != nil {
			return nil, err
		}
		args = append(args, taskArgs(cfg, s)...)
	}

	args = append(args, imageArgs(agent.Image)...)
	if (s.Mode == "task" && s.Detach) || (s.Mode != "task" && s.Prompt != "") {
		// Nobody types into a background task or a question, and codex exec
		// waits for its stdin to end.
		args = append(args, "sh", "-c", `exec "$@" </dev/null`, "sh")
	}
	if s.Mode == "task" {
		// "{prompt}" stays as is: box-task replaces it with the prompt it builds
		// in the VM (the issue, the review comments), see task_run_agent.
		args = append(args, "box-task")
		args = append(args, agent.TaskCommand...)
	} else if s.Prompt != "" {
		for _, a := range agent.TaskCommand {
			args = append(args, strings.ReplaceAll(a, "{prompt}", s.Prompt))
		}
	} else if s.Bare {
		args = append(args, agent.Command[0])
		args = append(args, s.Args...)
	} else {
		args = append(args, agent.Command...)
		args = append(args, s.Args...)
	}
	return &Plan{Name: s.Name, Args: args, Env: env, KeepOnFailure: s.Mode == "task"}, nil
}

// SessionServices returns the services a session reaches: the mode's, the
// agent's LLM, the registries with --docker and what a project profile adds.
func SessionServices(cfg *config.Config, s Session) ([]string, error) {
	names, err := cfg.AgentServices(s.Mode, s.Agent)
	if err != nil {
		return nil, err
	}
	if s.Docker {
		names = append(names, cfg.Docker.Services...)
	}
	for _, name := range s.Services {
		if _, ok := cfg.Services[name]; !ok {
			return nil, fmt.Errorf("нет сервиса %q", name)
		}
	}
	names = append(names, s.Services...)
	// Read-only holds only where the rules proxy sees requests: on 443. A
	// project profile's service elsewhere stays out of the session.
	if cfg.Modes[s.Mode].ReadOnly {
		llm := cfg.LLMServices()
		names = slices.DeleteFunc(names, func(n string) bool { return !llm[n] && cfg.Services[n].TCPPort() != 443 })
	}
	// One service twice would hand msb its secret twice.
	return dedupStrings(names), nil
}

// SessionName is a fresh sandbox name for a session of the mode.
func SessionName(mode string) string {
	return fmt.Sprintf("box-%s-%s-%04x", mode, time.Now().Format("150405"), rand.IntN(1<<16))
}

// imageArgs ends the msb flags with the image and the "--" before the command.
func imageArgs(image string) []string {
	// A bare name like box-claude:latest is a locally built image. Never let msb
	// fall back to Docker Hub for it: anyone can publish an image under that name.
	if !hasRegistry(image) {
		return []string{"--pull", "never", image, "--"}
	}
	return []string{image, "--"}
}

// hasRegistry reports whether an image reference names its registry, as
// Docker reads it: a first path segment with a dot or a port, or localhost. The
// tag and digest go first: the dot in box-my:1.2 is not a registry's.
func hasRegistry(image string) bool {
	name, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	first, _, ok := strings.Cut(name, "/")
	return ok && (strings.ContainsAny(first, ".:") || first == "localhost")
}

// MsbHome is microsandbox's directory: its binaries, images and sandboxes.
// install.sh and msb itself take it from $MSB_HOME, else ~/.microsandbox.
func MsbHome() string {
	if h := os.Getenv("MSB_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".microsandbox")
}

// Msb returns the msb binary: the one install.sh put into MsbHome, whose
// sha256 box doctor checks. Another msb earlier on PATH must not take its
// place; PATH is used only when there is none there.
func Msb() (string, error) {
	p := filepath.Join(MsbHome(), "bin", "msb")
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	if p, err := exec.LookPath("msb"); err == nil {
		return p, nil
	}
	return "", errors.New("microsandbox не установлен: запустите install.sh")
}

// Command returns an exec.Cmd for the plan, wired to the current terminal.
func (p *Plan) Command() (*exec.Cmd, error) {
	msb, err := Msb()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(msb, p.Args...)
	cmd.Env = append(os.Environ(), p.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd, nil
}
