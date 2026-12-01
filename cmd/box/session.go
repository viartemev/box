package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"box/internal/config"
	"box/internal/sandbox"
)

func session(mode string, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet(mode, flag.ContinueOnError)
	agent := fs.String("agent", cfg.DefaultAgent, "агент: "+strings.Join(agentNames(cfg), ", "))
	docker := fs.Bool("docker", false, "Docker внутри песочницы")
	detach := fs.Bool("d", false, "task: запустить в фоне и вернуть управление")
	var topts taskOptions
	topts.register(fs)
	fresh := fs.Bool("fresh", false, "с чистого листа: ни истории агента и образов Docker прошлых сессий, ни сохранения этой")
	dry := fs.Bool("dry-run", false, "показать, что получит агент (папка, сервисы, токены, пакеты), и не запускать")
	var flags sessionFlags
	flags.register(fs)
	untrusted := fs.Bool("untrusted", false, "чужой код: папка только на чтение, сеть только к LLM; токен LLM, отправленный не туда, останавливает VM")
	folder := fs.String("C", "", "папка проекта, по умолчанию текущая")

	var ports portList
	fs.Var(&ports, "port", "проброс порта ПОРТ[:ПОРТ_В_VM] на 127.0.0.1 хоста; можно несколько раз")
	// Everything after "--" goes to the agent untouched; flag.Parse would eat the "--".
	var agentArgs []string
	dashdash := false
	if i := slices.Index(args, "--"); i >= 0 {
		args, agentArgs, dashdash = args[:i], args[i+1:], true
	}
	rest, err := parseFlags(fs, args, -1)
	if err != nil {
		return err
	}
	set := flagsSet(fs)
	if *untrusted {
		if mode != "box" {
			return fmt.Errorf("--untrusted — для box [папка]; box %s — уже свой режим", mode)
		}
		mode = "untrusted"
	}
	if mode == "task" {
		// box task "задача" in a clone of the project: the repo is the folder's.
		if len(topts.repos) == 0 {
			dir := cmp.Or(*folder, ".")
			repo, err := repoOfFolder(cfg, dir)
			if err != nil {
				return err
			}
			topts.repos = []string{repo}
			fmt.Fprintf(os.Stderr, "box: репозиторий — %s (remote папки %s; другой — --repo)\n", repo, dir)
		} else if set["C"] {
			return errors.New("-C и --repo вместе: репозиторий берётся либо из папки, либо из --repo")
		}
	}
	if dashdash && mode != "box" && mode != "untrusted" {
		// The agent runs its task_command with the prompt box builds: arguments
		// after -- would be dropped without a word.
		return fmt.Errorf("box %s не передаёт агенту аргументы после --: команду задаёт task_command агента (box agents)", mode)
	}
	prompt := ""
	switch mode {
	case "task":
	case "ask":
		// box ask как устроен модуль оплаты: the words are the question, the folder is -C.
		if prompt = strings.TrimSpace(strings.Join(rest, " ")); prompt == "" {
			return errors.New(`использование: box ask [-d] [--agent A] [-C папка] "вопрос"`)
		}
		rest = nil
		if *folder != "" {
			rest = []string{*folder}
		}
	default:
		// A mistyped command (box sevice list) lands here as a folder name.
		if len(rest) > 0 && !isDir(rest[0]) {
			return fmt.Errorf(`%q — не команда box и не папка. Вопрос агенту: box ask "как устроен модуль оплаты?". Команды: box help`, rest[0])
		}
		if *folder != "" {
			if len(rest) > 0 {
				return fmt.Errorf("папка указана дважды: -C %s и %s", *folder, rest[0])
			}
			rest = []string{*folder}
		}
	}
	if mode != "task" {
		for _, name := range taskFlagNames {
			if set[name] {
				return fmt.Errorf("--%s работает только с box task", name)
			}
		}
	}
	s := sandbox.Session{Mode: mode, Agent: *agent, Docker: *docker, Args: agentArgs, Ports: ports}
	if mode != "task" {
		s.Prompt = prompt
		s.Detach = *detach
		if len(rest) > 1 {
			return errors.New("укажите одну папку; аргументы агента — после --")
		}
		// Before flags.apply: the project profile is looked up by this folder,
		// and with an empty Workdir it was the profile of the current one.
		s.Workdir = "."
		if len(rest) == 1 {
			s.Workdir = rest[0]
		}
	}
	if *detach && mode != "task" && prompt == "" {
		return errors.New(`-d работает с box task и box ask: работе вместе с агентом нужен терминал`)
	}

	if len(ports) > 0 && (mode == "task" || *detach) {
		return errors.New("--port работает только с box [папка]: задачу без участия смотреть некому")
	}
	p, err := flags.apply(cfg, &s, set)
	if err != nil {
		return err
	}
	var tasks []sandbox.Session
	if mode == "task" {
		// Before the agent question: a wrong command line must not wait for an answer first.
		if tasks, err = taskSessions(s, topts, rest, *detach, set, os.Stdin); err != nil {
			return err
		}
	}
	// The agent of a project profile is taken as given, like --agent.
	if !*dry && !set["agent"] && (p == nil || p.Agent == "") && isTerminal() {
		if _, ok := cfg.Agents[s.Agent]; ok {
			name, save := chooseAgent(cfg, s.Agent, func(n string) agentState { return loginState(cfg, n) }, ask)
			if save {
				if err := agentsDefault(name); err != nil {
					return err
				}
			}
			s.Agent = name
		}
	}
	if mode == "task" {
		for i := range tasks {
			tasks[i].Agent = s.Agent
			// Checked before prepare: it may build an image for minutes.
			err = sandbox.Check(cfg, tasks[i])
			if errors.Is(err, config.ErrTaskTarget) && !*dry && isTerminal() {
				cfg, err = chooseTaskTarget(cfg)
				if err == nil {
					err = sandbox.Check(cfg, tasks[i])
				}
			}
			if err != nil {
				return err
			}
		}
		if *dry {
			for _, t := range tasks {
				if err := dryRun(os.Stdout, cfg, t, p); err != nil {
					return err
				}
			}
			return nil
		}
		if *detach {
			return startBackground(cfg, tasks, sessionOptions{})
		}
		s = tasks[0]
	} else if err := sandbox.Check(cfg, s); err != nil {
		// The mode, the agent and the folder are refused before the host is touched.
		return err
	} else if *dry {
		return dryRun(os.Stdout, cfg, s, p)
	}
	o := sessionOptions{fresh: *fresh, history: true}
	if *detach {
		return startBackground(cfg, []sandbox.Session{s}, o)
	}
	return runSession(cfg, s, o)
}

// sessionOptions are the choices of the command line the pipeline acts on.
type sessionOptions struct {
	backgroundEntry *journalEntry // the start recorded before dispatch
	fresh           bool          // --fresh: no history or Docker volume
	history         bool          // modes with a folder keep the agent's history; box exec does not
}

// runSession takes a checked session (sandbox.Check) to its end. box, box ask,
// box task and box exec all come here, so the order of the steps is written
// once: prepare the host, then launch the sandbox.
func runSession(cfg *config.Config, s sandbox.Session, o sessionOptions) error {
	secrets, err := prepareSession(cfg, &s)
	if err != nil {
		return err
	}
	// From here on the session holds things to give back (a clone, volumes, a
	// proxy, the sandbox): a signal must not kill box before it does. prepare
	// holds nothing yet, and a login prompt in it has its own Ctrl-C.
	g := guardSignals()
	defer g.stop()
	return launch(cfg, s, secrets, o, g)
}

// launch runs one prepared session: cache and history volumes, the rules
// proxy, the snapshot for the report, Build, then the VM with the report and
// the journal. A session in the background comes here too, in its own box
// process (backgroundChild).
func launch(cfg *config.Config, s sandbox.Session, secrets sandbox.Secrets, o sessionOptions, g *signalGuard) error {
	defer dockerCache(cfg, &s, o.fresh)()
	defer goCache(cfg, &s)()
	defer toolchainCaches(cfg, &s)()
	if o.history {
		defer historyVolume(cfg, &s, o.fresh)()
	}
	finish, err := startPolicy(cfg, &s)
	if err != nil {
		return err
	}
	forgetPolicy := g.onAbort(func() { finish(errInterrupted) })
	// Before Build: the plan takes the nested .git to mount read-only from it.
	snapshot(cfg, &s)
	plan, err := sandbox.Build(cfg, s, secrets)
	if err == nil {
		for _, p := range s.Ports {
			// A server on the VM's loopback is not reached by msb's forwarding (checked with msb 0.7.14).
			fmt.Fprintf(os.Stderr, "box: 127.0.0.1:%d на хосте → порт %d в VM; сервис в VM должен слушать 0.0.0.0, не 127.0.0.1 (например: vite --host 0.0.0.0, next dev -H 0.0.0.0)\n", p.Host, p.Guest)
		}
		err = runReported(cfg, plan, s, g, o.backgroundEntry)
	}
	forgetPolicy()
	finish(err)
	return err
}

// portList collects repeated -p flags.
type portList []sandbox.Port

func (l *portList) String() string {
	var out []string
	for _, p := range *l {
		out = append(out, p.String())
	}
	return strings.Join(out, ",")
}

func (l *portList) Set(v string) error {
	p, err := sandbox.ParsePort(v)
	if err != nil {
		return err
	}
	*l = append(*l, p)
	return nil
}

// execAgent runs the agent over stdio with the current directory mounted at
// the same path. It is the entry point for IDEs and other orchestrators.
func execAgent(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	agent := fs.String("agent", cfg.DefaultAgent, "агент")
	var flags sessionFlags
	flags.register(fs)
	var agentArgs []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, agentArgs = args[:i], args[i+1:]
	}
	if pos, err := parseFlags(fs, args, -1); err != nil {
		return err
	} else if len(pos) > 0 {
		return fmt.Errorf("%q: папка box exec — текущая, аргументы агента — после --", pos[0])
	}
	if _, ok := cfg.Agents[*agent]; !ok {
		return fmt.Errorf("нет агента %q", *agent)
	}
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	s := sandbox.Session{
		Mode: "box", Agent: *agent, Workdir: wd, Args: agentArgs,
		SamePath: true, NoTTY: true, Bare: true,
	}
	if _, err := flags.apply(cfg, &s, flagsSet(fs)); err != nil {
		return err
	}
	if err := sandbox.Check(cfg, s); err != nil {
		return err
	}
	// No history volume here: the caller keeps track of its own sessions.
	return runSession(cfg, s, sessionOptions{})
}

// runPlan runs the session and removes the sandbox afterwards. Ctrl-C reaches
// the agent through the terminal; box itself waits so that it can clean up
// (see signalGuard). It returns what the sandbox blocked.
func runPlan(cfg *config.Config, plan *sandbox.Plan, g *signalGuard) (b blocked, err error) {
	cmd, err := plan.Command()
	if err != nil {
		return b, err
	}
	keep := false
	defer func() {
		if !keep {
			plan.Remove()
		}
	}()
	// Before the start: the resolver's log has no timestamps, and the first
	// lookups of the VM must not fall before the remembered offset.
	w := watchSession(plan.Name)
	// Which hosts carry the agent's models decides whether a blocked request is
	// fatal: the watcher needs it before msb starts.
	w.watchLLM(cfg)
	if err := g.boot(func() (*os.Process, error) {
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd.Process, nil
	}); err != nil {
		return b, err
	}
	// Deferred last, so it runs first: the summary reads msb's log of the
	// sandbox, which is deleted together with it.
	defer func() { b = w.report() }()
	err = w.wait(cmd, plan.Name)
	g.exited()
	switch sessionEnd(err, plan.KeepOnFailure) {
	case endKeep:
		// A failed push or MR must not take the agent's commits with it.
		keep = true
		fmt.Fprintf(os.Stderr, `box: задача завершилась с ошибкой, песочница %[1]s оставлена: работа агента в /home/agent/work.
  забрать файлы:  msb cp %[1]s:/home/agent/work ./task-work
                  (там .git, созданный агентом: не выполняйте в этой папке git-команды)
  удалить:        box clean session %[1]s
`, plan.Name)
	case endPartialMR:
		fmt.Fprintln(os.Stderr, "box: агент завершился с ошибкой, но сделанное уже в draft MR с пометкой «не завершено». Песочница удалена.")
	}
	return b, err
}

// errInterrupted ends a session that a signal stopped before its VM ran.
var errInterrupted = errors.New("сессия прервана")

// prepareSession is prepare; tests replace it to see that bad arguments are
// refused before the host is touched.
var prepareSession = prepare

// prepareInteractiveSession is prepareInteractive; tests replace it together
// with prepareSession when running background flows.
var prepareInteractiveSession = prepareInteractive

// taskPartialMR is the exit code of box-task (EXIT_PARTIAL_MR in
// images/base/box-task) for "the agent failed, but its work is already in a
// draft MR marked unfinished". The two values must stay equal:
// TestBoxTaskAgentFailedPartialMR runs box-task and checks it.
const taskPartialMR = 3

type sessionOutcome int

const (
	endRemove    sessionOutcome = iota // success, or a failure with nothing to save
	endKeep                            // task failed before its work left the VM
	endPartialMR                       // task failed, but its work is in an MR
)

// sessionEnd decides what happens to the sandbox after the session ended with
// err. Only a task keeps it, and only while the VM holds the sole copy of the
// work: once box-task has opened the MR, a kept sandbox is just a leftover.
func sessionEnd(err error, keepOnFailure bool) sessionOutcome {
	if err == nil || !keepOnFailure {
		return endRemove
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == taskPartialMR {
		return endPartialMR
	}
	return endKeep
}
