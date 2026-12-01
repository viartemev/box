package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"box/internal/auth"
	"box/internal/config"
	"box/internal/keychain"
)

const agentsUsage = `box agents — агенты в песочнице

  box agents                      агенты: готов, нет входа или нет образа
  box agents add <имя> <источник> --llm <сервис> [--command "cmd флаги"]
                 [--task-command "cmd -p {prompt}"] [--instructions ~/.x/AGENTS.md] [--description "…"]
                 [--env KEY=value]…
                                  подключить агента: box пишет Dockerfile поверх box-base
                                  и конфиг, образ соберётся при первом запуске. Источник — один из:
      --npm <пакет>               пакет npm
      --pip <пакет>[==версия]     пакет PyPI, ставится в свой venv /opt/<имя>
      --binary <https-URL> --sha256 <hex> [--bin путь/в/архиве]
                                  сборка linux/arm64: бинарник, .tar.gz или .zip
      --dockerfile <папка>        своя папка с Dockerfile (FROM ${BASE}), box на неё ссылается
  box agents default <имя>        агент по умолчанию
  box agents rm <имя>             убрать агента, подключённого через add

LLM-сервис для своего агента заводится как обычный: box service add <имя> --host … --description …
--env — обычные переменные агента в VM (адрес API, модель, флаги). Значение попадает в VM как есть:
секреты сюда не кладутся, для них сервисы.
Агенту с подпиской (OAuth) нужна схема входа в box — такие агенты добавляет релиз box.
`

var agentsCommands = []command{
	{run: noArgs(agentsList)},
	{name: "list", run: noArgs(agentsList)},
	{name: "add", run: agentsAdd},
	{name: "default", run: oneName("box agents default <имя>", agentsDefault)},
	{name: "rm", run: oneName("box agents rm <имя>", agentsRemove)},
}

func agentsList() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "АГЕНТ\tСОСТОЯНИЕ\tОПИСАНИЕ\tLLM")
	for _, name := range sortedAgentNames(cfg) {
		a := cfg.Agents[name]
		var problems []string
		if !loginState(cfg, name).ready {
			problems = append(problems, "нет входа: box login "+cfg.Services[a.LLM].Secret)
		}
		if ok, err := imageLoaded(a.Image); err == nil && !ok {
			problems = append(problems, "образ соберётся при первом запуске")
		}
		state := "готов"
		if len(problems) > 0 {
			state = strings.Join(problems, "; ")
		}
		if name == cfg.DefaultAgent {
			state += " (по умолчанию)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, state, dash(a.Description), cfg.Services[a.LLM].Host)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Printf("\nагент по умолчанию: %s — %s\n", cfg.DefaultAgent, defaultAgentSource(cfg))
	return nil
}

// defaultAgentSource says which file the default agent comes from and which
// files it overrides: default_agent is set in several places, and the one in
// box.yaml loses to box.d without a word.
func defaultAgentSource(cfg *config.Config) string {
	from := cfg.DefaultAgentFrom
	if len(from) == 0 {
		return "встроенное значение"
	}
	s := "из " + from[len(from)-1]
	if len(from) > 1 {
		s += " (перекрывает " + strings.Join(from[:len(from)-1], ", ") + ")"
	}
	return s
}

// ensureLogin asks for the agent's LLM login when there is none, instead of
// failing the session: the first `box` sets the agent up. Without a terminal
// (bb, scripts) it fails with the command to run.
func ensureLogin(cfg *config.Config, name string) error {
	if loginState(cfg, name).ready {
		return nil
	}
	svc := cfg.Services[cfg.Agents[name].LLM]
	if !isTerminal() {
		return fmt.Errorf("агенту %s нужен вход: box login %s", name, svc.Secret)
	}
	question := fmt.Sprintf("Агент %s ещё не настроен: нет входа %s. Войти сейчас?", name, svc.Secret)
	if svc.Auth != "" {
		if d, err := auth.Get(svc.Auth); err == nil && d.Found != nil && d.Found() {
			question = fmt.Sprintf("Агент %s ещё не настроен, но на этом Mac есть вход. Перенести его в box?", name)
		}
	}
	if !confirm(question) {
		return fmt.Errorf("без входа агент не запустится: box login %s", svc.Secret)
	}
	return login([]string{svc.Secret})
}

// hasToken reports whether the service has what its token needs before a
// session: no secret at all, a Keychain entry, or a scheme that keeps nothing
// there (auth: command runs its command when the session starts).
func hasToken(svc config.Service) (bool, error) {
	if !svc.InKeychain() {
		return true, nil
	}
	return keychain.Exists(svc.Secret)
}

func confirm(question string) bool { return yes(ask(question + " [Y/n] ")) }

// noAnswer is what ask returns when the input ends before a whole line
// (Ctrl-D, a closed pipe): nobody answered, and no question takes that for
// consent or for a choice, unlike an empty line (Enter), which means the default.
const noAnswer = "\x04"

// ask prints a prompt and reads one line of the answer from the terminal.
func ask(prompt string) string {
	fmt.Fprint(os.Stderr, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		fmt.Fprintln(os.Stderr)
		return noAnswer
	}
	return strings.TrimSpace(line)
}

func yes(answer string) bool {
	switch strings.ToLower(answer) {
	case "", "y", "yes", "д", "да":
		return true
	}
	return false
}

// agentState is what box knows about an agent's login before a session.
type agentState struct {
	ready bool // starts without a login prompt: a secret of its LLMs is there, or none is needed
	onMac bool // its login scheme found a login on this Mac to import
}

func loginState(cfg *config.Config, name string) agentState {
	a := cfg.Agents[name]
	var st agentState
	for _, s := range a.LLMs() {
		if ok, err := hasToken(cfg.Services[s]); err == nil && ok {
			st.ready = true
		}
	}
	svc := cfg.Services[a.LLM]
	if svc.Auth != "" {
		if d, err := auth.Get(svc.Auth); err == nil && d.Found != nil {
			st.onMac = d.Found()
		}
	}
	return st
}

// chooseAgent picks the agent of a session started without --agent. The
// default agent stays when it has a login. Otherwise the person has another
// subscription: one ready agent is offered instead, and with none ready all
// agents are listed, the one with a login on this Mac first. It returns the
// agent and whether the choice should become the default, so it is asked once.
func chooseAgent(cfg *config.Config, current string, state func(string) agentState, ask func(string) string) (string, bool) {
	if state(current).ready {
		return current, false
	}
	names := sortedAgentNames(cfg)
	var ready []string
	for _, n := range names {
		if n != current && state(n).ready {
			ready = append(ready, n)
		}
	}
	if len(ready) == 1 {
		q := fmt.Sprintf("У %s нет входа, а у %s есть. Запускать %s по умолчанию? [Y/n] ", current, ready[0], ready[0])
		if yes(ask(q)) {
			return ready[0], true
		}
		return current, false
	}
	// Suggested: an agent with a login, else one whose login is on this Mac, else the default.
	suggest, rank := 0, 0
	var b strings.Builder
	b.WriteString("Какого агента запускать?\n")
	for i, n := range names {
		st := state(n)
		mark, r := "", 0
		switch {
		case st.ready:
			mark, r = " — вход есть", 3
		case st.onMac:
			mark, r = " — найден вход на этом Mac", 2
		case n == current:
			r = 1
		}
		if r > rank {
			suggest, rank = i+1, r
		}
		fmt.Fprintf(&b, "  %d) %-8s %s%s\n", i+1, n, cfg.Agents[n].Description, mark)
	}
	fmt.Fprintf(&b, "Номер [%d]: ", suggest)
	answer := ask(b.String())
	i := suggest
	if answer == noAnswer {
		return current, false
	}
	if answer != "" {
		if _, err := fmt.Sscan(answer, &i); err != nil || i < 1 || i > len(names) {
			fmt.Fprintf(os.Stderr, "box: нет агента с номером %q, запускаю %s\n", answer, current)
			return current, false
		}
	}
	return names[i-1], true
}

// agentsFile keeps the agents of box agents add and the default agent.
func agentsFile() string { return filepath.Join(config.Dir(), "box.d", "agents.yaml") }

// agentsDir holds the Dockerfiles of added agents: agents/<name>/Dockerfile.
func agentsDir() string { return filepath.Join(config.Dir(), "agents") }

// userAgent is what box agents add writes. Fields it lacks (providers, files)
// may be added by hand: box rewrites only the entries it changes.
type userAgent struct {
	Description  string            `yaml:"description,omitempty"`
	Image        string            `yaml:"image"`
	Build        string            `yaml:"build"`
	Command      []string          `yaml:"command"`
	TaskCommand  []string          `yaml:"task_command,omitempty"`
	LLM          string            `yaml:"llm"`
	Instructions []string          `yaml:"instructions,omitempty"`
	Env          map[string]string `yaml:"env,omitempty"`
}

type userAgents struct {
	DefaultAgent string               `yaml:"default_agent,omitempty"`
	Agents       map[string]userAgent `yaml:"agents,omitempty"`
}

func updateAgents(change func(*userAgents) error) (*config.Config, error) {
	return updateBoxd(agentsFile(), "# Агенты из box agents add и агент по умолчанию. Можно править руками: формат тот же, что в box.yaml.\n", change)
}

var (
	npmPackage = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*(@[A-Za-z0-9._^~-]+)?$`)
	// A PyPI name with optional extras and an exact version: aider-chat, httpie==3.2.4.
	pipPackage = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?(\[[A-Za-z0-9._,-]+\])?(==[A-Za-z0-9.+!_-]+)?$`)
	// The URL lands in a shell word of the Dockerfile: no quotes, $, backslashes or spaces.
	binaryURL = regexp.MustCompile(`^https://[A-Za-z0-9._~:/?#@!&()*+,;=%-]+$`)
	// A path inside the archive: relative, plain characters.
	archivePath = regexp.MustCompile(`^[A-Za-z0-9._+-]+(/[A-Za-z0-9._+-]+)*$`)
	// The command a pip or binary agent is installed as in /usr/local/bin.
	binName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	// A command is passed to the image as words, never through a shell.
	commandWord = regexp.MustCompile(`^[A-Za-z0-9_./=:{}-]+$`)
)

type agentSpec struct {
	// Where the agent comes from: exactly one of npm, pip, binary, dockerfile.
	npm, pip, binary, dockerfile                         string
	sha256, bin                                          string // of binary
	llm, command, taskCommand, instructions, description string
	// env are --env flags, KEY=value each; the config checks the names.
	env []string
}

// newAgent validates box agents add and returns the config entry and the
// Dockerfile. With --dockerfile the Dockerfile is the person's own: the entry
// points at their directory and the returned Dockerfile is empty.
func newAgent(name string, spec agentSpec, cfg *config.Config) (userAgent, string, error) {
	var a userAgent
	if !config.AgentName.MatchString(name) {
		return a, "", fmt.Errorf("имя агента: строчные латинские буквы, цифры и дефис: %q", name)
	}
	if _, ok := cfg.Agents[name]; ok {
		return a, "", fmt.Errorf("агент %q уже есть", name)
	}
	sources := 0
	for _, s := range []string{spec.npm, spec.pip, spec.binary, spec.dockerfile} {
		if s != "" {
			sources++
		}
	}
	if sources != 1 {
		return a, "", errors.New("откуда ставить агента: укажите ровно одно из --npm, --pip, --binary или --dockerfile")
	}
	if spec.binary == "" && (spec.sha256 != "" || spec.bin != "") {
		return a, "", errors.New("--sha256 и --bin — только вместе с --binary")
	}
	svc, ok := cfg.Services[spec.llm]
	if !ok {
		return a, "", fmt.Errorf("--llm: нет сервиса %q. Заведите его: box service add %s --host … --description …", spec.llm, spec.llm)
	}
	// A token command is a plain token; other schemes are subscriptions.
	if svc.Auth != "" && svc.Auth != auth.Command {
		return a, "", fmt.Errorf("--llm: %s — вход по подписке (%s), его понимает только свой агент", spec.llm, svc.Auth)
	}
	if spec.command == "" {
		spec.command = name
	}
	words := func(flagName, s string) ([]string, error) {
		f := strings.Fields(s)
		for _, w := range f {
			if !commandWord.MatchString(w) {
				return nil, fmt.Errorf("%s: недопустимое слово %q (команда идёт без shell)", flagName, w)
			}
		}
		return f, nil
	}
	var err error
	if a.Command, err = words("--command", spec.command); err != nil {
		return a, "", err
	}
	if len(a.Command) == 0 {
		return a, "", errors.New("--command: пустая команда")
	}
	if spec.taskCommand != "" {
		if a.TaskCommand, err = words("--task-command", spec.taskCommand); err != nil {
			return a, "", err
		}
		if !slices.Contains(a.TaskCommand, "{prompt}") {
			return a, "", errors.New("--task-command: нужно слово {prompt} — туда подставится задача")
		}
	}
	if spec.instructions != "" {
		a.Instructions = []string{spec.instructions}
	}
	if strings.ContainsAny(spec.description, "\r\n") {
		return a, "", errors.New("--description: одна строка")
	}
	a.Description = spec.description
	for _, kv := range spec.env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return a, "", fmt.Errorf("--env: нужно KEY=value: %q", kv)
		}
		if _, dup := a.Env[k]; dup {
			return a, "", fmt.Errorf("--env: %s задана дважды", k)
		}
		if a.Env == nil {
			a.Env = map[string]string{}
		}
		a.Env[k] = v
	}
	a.Image = "box-" + name + ":latest"
	a.Build = "~/.config/box/agents/" + name
	a.LLM = spec.llm
	if spec.dockerfile != "" {
		dir, err := agentDockerfileDir(spec.dockerfile)
		if err != nil {
			return a, "", err
		}
		a.Build = dir
		return a, "", nil
	}
	install, err := agentInstall(name, spec, a)
	if err != nil {
		return a, "", err
	}
	dockerfile := fmt.Sprintf(`# Агент %s для box (сгенерировано box agents add). Можно править: образ пересоберёт
# box images build. Или удалите его из microsandbox (msb image rm %s) — он соберётся
# при следующем запуске агента.
ARG BASE=box-base:latest
FROM ${BASE}

%s`, name, a.Image, install)
	return a, dockerfile, nil
}

// agentInstall returns the Dockerfile steps that install the agent from npm,
// PyPI or a release binary. The build runs as root: box-base sets no USER.
func agentInstall(name string, spec agentSpec, a userAgent) (string, error) {
	switch {
	case spec.npm != "":
		if !npmPackage.MatchString(spec.npm) {
			return "", fmt.Errorf("--npm: имя пакета npm, например @acme/agent или agent@1.2.3: %q", spec.npm)
		}
		return fmt.Sprintf(`RUN npm install -g --no-fund --no-audit %q \
 && npm cache clean --force
`, spec.npm), nil

	case spec.pip != "":
		if !pipPackage.MatchString(spec.pip) {
			return "", fmt.Errorf("--pip: имя пакета PyPI, например aider-chat или httpie==3.2.4: %q", spec.pip)
		}
		// The venv's scripts are linked into PATH one by one: the venv's own
		// python and pip must not shadow the system ones.
		var links []string
		for _, cmd := range [][]string{a.Command, a.TaskCommand} {
			if len(cmd) > 0 && !slices.Contains(links, cmd[0]) {
				if !binName.MatchString(cmd[0]) {
					return "", fmt.Errorf("--pip: команда %q — путь, а нужно имя скрипта пакета (например, aider)", cmd[0])
				}
				links = append(links, cmd[0])
			}
		}
		venv := "/opt/" + name
		var b strings.Builder
		// python3 may not be in an older box-base that Docker already has: box
		// rebuilds the base only when it is missing. Debian keeps ensurepip
		// (needed by venv) in python3-venv, so that is what is checked.
		b.WriteString(`RUN if ! python3 -c 'import ensurepip' 2>/dev/null; then \
      apt-get update \
      && apt-get install -y --no-install-recommends python3 python3-venv \
      && rm -rf /var/lib/apt/lists/*; \
    fi
`)
		fmt.Fprintf(&b, "RUN python3 -m venv %s \\\n && %s/bin/pip install --no-cache-dir --disable-pip-version-check %q", venv, venv, spec.pip)
		for _, l := range links {
			fmt.Fprintf(&b, " \\\n && test -x %s/bin/%s \\\n && ln -s %s/bin/%s /usr/local/bin/%s", venv, l, venv, l, l)
		}
		b.WriteString("\n")
		return b.String(), nil

	default:
		return binaryInstall(spec, a.Command[0])
	}
}

// binaryInstall downloads a release, checks its sha256 and puts the binary
// into /usr/local/bin as cmd. The check is a RUN step, not ADD --checksum:
// Docker without buildx falls back to the legacy builder, which ignores
// --checksum without a word.
func binaryInstall(spec agentSpec, cmd string) (string, error) {
	u, err := url.Parse(spec.binary)
	if err != nil || !binaryURL.MatchString(spec.binary) || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("--binary: https-адрес сборки linux/arm64 без логина в адресе: %q", spec.binary)
	}
	sum := strings.ToLower(spec.sha256)
	if !config.SHA256Hex.MatchString(sum) {
		return "", errors.New("--sha256 обязателен с --binary: 64 hex-символа (из checksums релиза)")
	}
	if !binName.MatchString(cmd) {
		return "", fmt.Errorf("--binary: команда %q — путь, а нужно имя, под которым бинарник ляжет в /usr/local/bin", cmd)
	}
	var unpack string
	switch p := strings.ToLower(u.Path); {
	case strings.HasSuffix(p, ".tar.gz") || strings.HasSuffix(p, ".tgz"):
		unpack = "tar -xzf /tmp/box-agent.download -C /tmp/box-agent"
	case strings.HasSuffix(p, ".zip"):
		unpack = "unzip -q /tmp/box-agent.download -d /tmp/box-agent"
	case strings.Contains(path.Base(p), ".tar.") || strings.HasSuffix(p, ".tar") || slices.ContainsFunc([]string{".tbz", ".tbz2", ".txz", ".bz2", ".xz", ".gz", ".7z", ".deb", ".rpm"}, func(s string) bool { return strings.HasSuffix(p, s) }):
		// Installed as a binary, it would fail only in the VM.
		return "", fmt.Errorf("--binary: из архивов понимаются .tar.gz и .zip, а не %s", path.Base(u.Path))
	}
	if spec.bin != "" && (unpack == "" || !archivePath.MatchString(spec.bin) || slices.Contains(strings.Split(spec.bin, "/"), "..")) {
		return "", fmt.Errorf("--bin: путь к бинарнику внутри .tar.gz или .zip, без ..: %q", spec.bin)
	}
	var b strings.Builder
	if strings.HasPrefix(unpack, "unzip") {
		b.WriteString(`RUN command -v unzip >/dev/null || { apt-get update \
      && apt-get install -y --no-install-recommends unzip \
      && rm -rf /var/lib/apt/lists/*; }
`)
	}
	fmt.Fprintf(&b, `RUN set -eu; \
    curl -fsSL --proto '=https' --retry 3 -o /tmp/box-agent.download %q; \
    echo "%s  /tmp/box-agent.download" | sha256sum -c -; \
`, spec.binary, sum)
	switch {
	case unpack == "":
		fmt.Fprintf(&b, "    install -m 0755 /tmp/box-agent.download /usr/local/bin/%s; \\\n", cmd)
	case spec.bin != "":
		fmt.Fprintf(&b, "    mkdir /tmp/box-agent; %s; \\\n    install -m 0755 /tmp/box-agent/%s /usr/local/bin/%s; \\\n", unpack, spec.bin, cmd)
	default:
		fmt.Fprintf(&b, `    mkdir /tmp/box-agent; %s; \
    f=$(find /tmp/box-agent -type f -name %s); \
    [ -n "$f" ] && [ "$(echo "$f" | wc -l)" -eq 1 ] || { echo "в архиве нет одного файла %s: укажите --bin" >&2; exit 1; }; \
    install -m 0755 "$f" /usr/local/bin/%s; \
`, unpack, cmd, cmd, cmd)
	}
	b.WriteString("    rm -rf /tmp/box-agent.download /tmp/box-agent\n")
	return b.String(), nil
}

// agentDockerfileDir checks --dockerfile and returns its absolute path. The
// directory is referenced, not copied: the person keeps editing it.
func agentDockerfileDir(dir string) (string, error) {
	if strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, dir[2:])
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(filepath.Join(dir, "Dockerfile")); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("--dockerfile: в папке %s нет файла Dockerfile", dir)
	}
	return dir, nil
}

// onBoxBase reports whether the final stage of a Dockerfile is built on
// box-base: its entrypoint and hooks add services and tools to the agent's
// instructions, set up git and the agent files, and drop root.
func onBoxBase(dockerfile string) bool {
	isBase := func(image string) bool {
		return image == "${BASE}" || image == "$BASE" || image == "box-base" || strings.HasPrefix(image, "box-base:")
	}
	stages := map[string]bool{} // stage name → built on box-base
	last := false
	for _, line := range strings.Split(dockerfile, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.EqualFold(f[0], "FROM") {
			continue
		}
		f = f[1:]
		for len(f) > 0 && strings.HasPrefix(f[0], "--") { // --platform=…
			f = f[1:]
		}
		if len(f) == 0 {
			continue
		}
		last = isBase(f[0]) || stages[strings.ToLower(f[0])]
		if len(f) == 3 && strings.EqualFold(f[1], "AS") {
			stages[strings.ToLower(f[2])] = last
		}
	}
	return last
}

func agentsAdd(args []string) error {
	fs := flag.NewFlagSet("agents add", flag.ContinueOnError)
	var spec agentSpec
	fs.StringVar(&spec.npm, "npm", "", "пакет npm с агентом")
	fs.StringVar(&spec.pip, "pip", "", "пакет PyPI с агентом (пакет или пакет==версия), ставится в свой venv")
	fs.StringVar(&spec.binary, "binary", "", "https-адрес сборки linux/arm64: бинарник, .tar.gz или .zip")
	fs.StringVar(&spec.sha256, "sha256", "", "sha256 файла из --binary (из checksums релиза)")
	fs.StringVar(&spec.bin, "bin", "", "путь к бинарнику внутри архива (по умолчанию — файл с именем команды)")
	fs.StringVar(&spec.dockerfile, "dockerfile", "", "своя папка с Dockerfile (FROM ${BASE}, ARG BASE=box-base:latest)")
	fs.StringVar(&spec.llm, "llm", "", "сервис LLM (box service list)")
	fs.StringVar(&spec.command, "command", "", "команда запуска с флагами (по умолчанию — имя агента)")
	fs.StringVar(&spec.taskCommand, "task-command", "", "команда для box task, {prompt} — текст задачи")
	fs.StringVar(&spec.description, "description", "", "что это за агент и что для него нужно (видно в box agents и при выборе)")
	fs.StringVar(&spec.instructions, "instructions", "", "файл инструкций агента в VM (~/…), туда box допишет сервисы и инструменты")
	fs.Func("env", "переменная агента в VM, KEY=value (можно несколько); не для секретов", func(kv string) error {
		spec.env = append(spec.env, kv)
		return nil
	})
	name, err := nameAndFlags(fs, args, "box agents add <имя> --npm|--pip|--binary|--dockerfile … --llm <сервис> (box agents help)")
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	a, dockerfile, err := newAgent(name, spec, cfg)
	if err != nil {
		return err
	}
	// With --dockerfile the directory is the person's: nothing is written there.
	dir := a.Build
	if dockerfile != "" {
		dir = filepath.Join(agentsDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := writeFileAtomic(filepath.Join(dir, "Dockerfile"), []byte(dockerfile)); err != nil {
			return err
		}
	}
	if _, err := updateAgents(func(u *userAgents) error {
		u.Agents[name] = a
		return nil
	}); err != nil {
		if dockerfile != "" {
			os.RemoveAll(dir)
		}
		return err
	}
	fmt.Fprintf(os.Stderr, "box: агент %s добавлен (%s, %s)\n", name, agentsFile(), filepath.Join(dir, "Dockerfile"))
	if data, err := os.ReadFile(filepath.Join(dir, "Dockerfile")); err == nil && !onBoxBase(string(data)) {
		fmt.Fprintln(os.Stderr, "  Dockerfile не поверх box-base (нужны ARG BASE=box-base:latest и FROM ${BASE}): без box-entry и его хуков агент не узнает о сервисах и инструментах, а git и файлы агента в VM не будут настроены")
	}
	if ok, _ := hasToken(cfg.Services[a.LLM]); !ok {
		fmt.Fprintf(os.Stderr, "  ключ LLM: box login %s\n", cfg.Services[a.LLM].Secret)
	}
	fmt.Fprintf(os.Stderr, "  запуск: box --agent %s   (образ соберётся при первом запуске)\n", name)
	if len(a.Instructions) == 0 {
		fmt.Fprintln(os.Stderr, "  без --instructions агент не узнает о сервисах и инструментах в VM")
	}
	return nil
}

func agentsDefault(name string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if _, ok := cfg.Agents[name]; !ok {
		return fmt.Errorf("нет агента %q (есть: %s)", name, strings.Join(sortedAgentNames(cfg), ", "))
	}
	cfg, err = updateAgents(func(u *userAgents) error {
		u.DefaultAgent = name
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "box: агент по умолчанию — %s (%s)\n", name, agentsFile())
	for _, w := range defaultAgentWarnings(cfg.DefaultAgentFrom, agentsFile()) {
		fmt.Fprintln(os.Stderr, "box: "+w)
	}
	return nil
}

// defaultAgentWarnings names the other files with default_agent around the one
// just written: an earlier one (box.yaml) no longer takes effect, a later one
// (another file in box.d) keeps the written value from taking effect.
func defaultAgentWarnings(from []string, written string) []string {
	i := slices.Index(from, written)
	var out []string
	for j, f := range from {
		switch {
		case j < i:
			out = append(out, fmt.Sprintf("default_agent в %s больше не действует: его перекрывает %s", f, written))
		case j > i:
			out = append(out, fmt.Sprintf("default_agent в %s перекрывает %s: выбор не подействует, пока его там не убрать", f, written))
		}
	}
	return out
}

func agentsRemove(name string) error {
	if !config.AgentName.MatchString(name) {
		return fmt.Errorf("имя агента: %q", name)
	}
	var image string
	if _, err := updateAgents(func(u *userAgents) error {
		a, ok := u.Agents[name]
		if !ok {
			return fmt.Errorf("агент %q подключён не через box agents add (встроенных убирайте в box.yaml)", name)
		}
		image = a.Image
		delete(u.Agents, name)
		if u.DefaultAgent == name {
			u.DefaultAgent = ""
		}
		return nil
	}); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(agentsDir(), name)); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "box: агент %s убран. Образ %s остался в microsandbox и Docker: msb image rm %s; docker image rm %s\n", name, image, image, image)
	return nil
}
