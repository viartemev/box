// Command box runs coding agents in microVMs without giving them real tokens.
// See ADR-002 for the design and the checks behind every default.
package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"box/internal/config"
	"box/internal/sandbox"
)

var version = "dev"

const usage = `box — агенты в microVM без настоящих токенов

Работа:
  box [папка]                    работать вместе: агент правит файлы и гоняет тесты в папке,
                                 читает и пишет в сервисы профиля; .git только на чтение
  box ask "вопрос"               спросить: агент ничего не меняет — папка и сервисы только
                                 на чтение; -d — в фоне, ответ в box logs
  box task "задача"              отдать целиком: клон в VM, ветка, draft MR
                                 (репо — текущей папки или --repo g/p; -d — в фоне)
  box ps [-n N]                  что идёт и чем кончилось: песочницы, задачи со ссылкой на MR,
                                 последние сессии (где, с чем, что заблокировано)
  box logs [-f] <имя>            вывод задачи (--dns или --policy — логи сети)

  --agent A                      другой агент (по умолчанию: box setup)

Настройка:
  box setup                      кто вы (разработчик, аналитик), агенты и сервисы, токены —
                                 по шагам; запускать снова, чтобы что-то поменять
  box doctor [--net]             проверить, что защита работает (--net — сеть и блокировки)
  box upgrade                    обновить box

Остальное — box help --all
`

const usageAll = `
Сессия:
  box --untrusted [папка]        чужой код: без сервисов и записи, сеть только к LLM
  box -C папка                   папка проекта, если не текущая (и для box ask, box task)
  box --docker                   Docker в VM; образы остаются для следующей сессии в этой папке
  box --port 8080[:80]           сервис из VM в браузере: 127.0.0.1:8080 хоста → порт 80 в VM
  box --cpus N | --memory 8G     ресурсы VM на эту сессию (вместо resources)
  box --mount папка[:путь][:ro|:rw]   ещё папка в VM, по умолчанию только чтение в /mnt/<имя>
  box --fresh                    без истории и образов Docker прошлых сессий; эта не сохранится
  box --dry-run [папка]          что получит агент здесь: папка, сервисы, токены, пакеты — без запуска
                                 (и box ask --dry-run, box task --dry-run)
  box -- <аргументы агента>      передать агенту что угодно как есть
  box shell [имя]                bash в идущей сессии

Задачи:
  box task --issue N | --jira KEY-1 | --mr N | --file путь|-      откуда задача
  box task --repo g/p (несколько — с -d) | -C папка | --branch имя | --timeout 30m

Подключить из каталога и своё:
  box catalog                    что можно подключить: сервисы компании и инструменты
  box catalog source <URL>       каталог компании поверх встроенного
  box add|rm <имя>               подключить или убрать
  box service list|add|set|rm|enable|disable   свой сервис с токеном (Sonar, Sentry, внутренний API)
  box tools [add|rm]             CLI-инструмент в VM
  box mcp [add|rm]               удалённый MCP-сервер
  box agents [add|default|rm]    агенты: готов ли, нет входа или образа; свой агент
  box pi import|model            провайдеры моделей pi и модель по умолчанию
  box project [init]             настройки для папки проекта: агент, сервисы, ресурсы, папки
  box login|logout <секрет>      токен вручную (то же делает box setup); значение — и из stdin
  box profile                    какой профиль стоит и какие есть (сменить — box setup)

Обслуживание:
  box clean [--running]          убрать остановленные песочницы, кроме задач (с --running — и работающие)
  box clean session <имя>        удалить одну завершённую сессию и её лог
  box clean state <папка>|--all  историю агентов и образы Docker проекта (список: box state ls)
  box images build [<агент>… | --machine | --all]   пересобрать образы (нужен Docker)
  box rotate                     перевыпустить PAT учётки агента сейчас
  box upgrade [--check] [--yes]  обновить box из клона: git fetch, перемотка ветки, ./install.sh
  box version                    версия и клон, из которого собран box

Для интеграций (bb, IDE):
  box exec [--agent A] … -- <аргументы агента>
                                 агент по stdio, папка — текущая, по тому же пути, что на хосте
  box machine up|exec|stop|rm|ls долгоживущие VM для плагинов (bb: box-bb)

У команд своя справка: box <команда> help.
Конфиг: встроенный → профиль → ~/.config/box/box.yaml → ~/.config/box/box.d
`

func main() {
	code, msg := exitStatus(run(os.Args[1:]))
	if msg != "" {
		fmt.Fprintln(os.Stderr, "box:", msg)
	}
	os.Exit(code)
}

// exitStatus turns what run returned into box's exit code and the message for
// stderr. The agent's own exit code comes back as a bare *exec.ExitError: it
// is passed on without "box: exit status N" (the agent has already said what
// went wrong), and an agent killed by a signal exits as a shell would, with
// 128+signal, not -1. A wrapped ExitError (git failed inside box) is box's
// own error and is printed.
func exitStatus(err error) (code int, msg string) {
	if err == nil {
		return 0, ""
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return 1, err.Error()
	}
	code = exitCode(exit)
	if err == error(exit) {
		return code, ""
	}
	return code, err.Error()
}

// exitCode is a finished process's exit code as a shell reports it: 128+signal
// for one killed by a signal, where ExitCode gives -1.
func exitCode(exit *exec.ExitError) int {
	if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return exit.ExitCode()
}

func run(args []string) error {
	if len(args) > 0 {
		if c, ok := findCommand(commands(), args[0]); ok {
			return c.exec("box "+args[0], args[1:])
		}
		// A mistyped command (box sevice list), before its flags are taken for box's.
		if s := suggest(args[0], commandNames(commands())); s != "" && !isDir(args[0]) {
			return fmt.Errorf("%q — не команда box и не папка; возможно, box %s?", args[0], s)
		}
	}
	// box [папка]: no command, or a flag or a folder first.
	return command{usage: usage, run: func(a []string) error { return session("box", a) }}.exec("box", args)
}

const askUsage = `box ask — спросить: агент ничего не меняет, папка и сервисы только на чтение

  box ask [-d] [--agent A] [-C папка] [--fresh] [--dry-run] вопрос…

Вопрос — все слова, кроме флагов; флаги можно ставить и после него. Папка — текущая или -C.
С -d — в фоне: ответ в box logs <имя>. Ресурсы и папки: --cpus, --memory, --mount.
`

const taskUsage = `box task — отдать задачу целиком: клон в VM, ветка, draft MR

  box task [флаги] "задача"
  box task --issue N | --jira KEY-1 | --mr N | --file путь|-      откуда задача
  box task --repo g/p (несколько — с -d) | -C папка | --branch имя | --timeout 30m
  box task -d …                  в фоне: ход в box ps и box logs <имя>
  box task --dry-run …           что получит агент, без запуска

Репозиторий — remote текущей папки, -C папки или --repo. Текст задачи, который начинается с -, — через --file.
`

const psUsage = `box ps [-n N] — песочницы сессий (идущие и завершённые, у задач — ссылка на MR)
и N последних сессий из журнала (по умолчанию 10, -n 0 — без них)
`

const logsUsage = `box logs [-f] <имя> — вывод сессии из box ps; -f — следить, пока идёт
box logs --dns | --policy [-f] [-n N] [<имя>] — лог DNS-резолвера или запрещённых прокси запросов
`

const doctorUsage = `box doctor [--net] — проверить, что защита работает; --net — только сеть и недавние блокировки
`

const shellUsage = `box shell [имя] — bash в идущей песочнице сессии; без имени — в единственной идущей
`

const execUsage = `box exec — агент по stdio для интеграций (bb, IDE): папка — текущая, по тому же пути, что на хосте

  box exec [--agent A] [--cpus N] [--memory 8G] [--mount …] -- <аргументы агента>
`

const cleanUsage = `box clean — убрать оставшиеся песочницы сессий и логи фоновых сессий

  box clean [--running]          остановленные песочницы, кроме задач (с --running — и работающие)
  box clean session <имя>        одна завершённая сессия и её лог (имя из box ps)
  box clean state <папка>|<том>|--all
                                 история агентов и образы Docker проекта (список: box state ls)
`

const upgradeUsage = `box upgrade [--check] [--yes] — обновить box из клона: git fetch, перемотка ветки, ./install.sh

  --check   только проверить, есть ли новые коммиты
  --yes     обновить без вопроса
`

const loginUsage = `box login <секрет> — сохранить токен в Keychain (то же делает box setup)
box logout <секрет> — удалить его

Значение — из терминала или stdin: echo $TOKEN | box login gitlab. Какие секреты есть: box service list.
`

const imagesUsageText = `box images build [<агент>… | --machine | --all] — пересобрать образы (нужен Docker)

Без аргументов — уже собранные (после обновления box); <агент> — его образ, --machine — образ машин, --all — все.
`

// commands are box's commands; box [папка] is what runs without one.
func commands() []command {
	return []command{
		{name: "ask", usage: askUsage, run: func(a []string) error { return session("ask", a) }},
		{name: "task", usage: taskUsage, run: func(a []string) error { return session("task", a) }},
		{name: "ps", usage: psUsage, run: ps},
		{name: "logs", usage: logsUsage, run: logs},
		{name: "shell", usage: shellUsage, run: shell},
		{name: "setup", usage: setupUsage, run: setupCommand},
		{name: "doctor", usage: doctorUsage, run: doctor},
		{name: "upgrade", usage: upgradeUsage, run: upgradeCommand},
		{name: "version", usage: "box version — версия и клон, из которого собран box\n", run: noArgs(func() error {
			printVersion(os.Stdout)
			return nil
		})},
		{name: "catalog", usage: catalogUsage, run: catalogCommand},
		{name: "add", usage: catalogUsage, run: addCommand},
		{name: "rm", usage: catalogUsage, run: rmCommand},
		{name: "service", usage: serviceUsage, subs: serviceCommands},
		{name: "tools", usage: toolsUsage, subs: toolsCommands},
		{name: "mcp", usage: mcpUsage, subs: mcpCommands},
		{name: "agents", usage: agentsUsage, subs: agentsCommands},
		{name: "pi", usage: piUsage, subs: piCommands},
		{name: "project", usage: projectsUsage, subs: projectCommands},
		{name: "profile", usage: profileUsage, run: profileCommand},
		{name: "login", usage: loginUsage, run: login},
		{name: "logout", usage: loginUsage, run: logout},
		{name: "state", usage: stateUsage, subs: stateCommands},
		{name: "clean", usage: cleanUsage, subs: []command{
			{run: clean},
			{name: "session", run: oneName("box clean session <имя из box ps>", func(name string) error {
				if !sandbox.IsSession(name) || strings.ContainsAny(name, "/\x00") {
					return errors.New("использование: box clean session <имя из box ps>")
				}
				return cleanSession(name)
			})},
			{name: "state", run: cleanState},
		}},
		{name: "images", usage: imagesUsageText, subs: []command{{name: "build", run: func(a []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			return imagesBuild(cfg, a)
		}}}},
		// For cron or launchd on machines where box itself is started rarely.
		{name: "rotate", usage: "box rotate — перевыпустить PAT учётки агента сейчас\n", run: noArgs(rotate)},
		{name: "exec", usage: execUsage, run: execAgent},
		{name: "machine", usage: machineUsage, subs: machineCommands},
		{name: "help", usage: usage, run: help},
		// A session in the background (startBackground), not for people.
		{name: "__session", run: func([]string) error { return backgroundChild(os.Stdin) }},
		// The rules proxy of bb machines, a user service (machinePolicy).
		{name: "__machine-policy-proxy", run: func([]string) error { return machinePolicyServe() }},
	}
}

// help is box help [--all | <команда>].
func help(args []string) error {
	switch {
	case len(args) == 0:
		fmt.Print(usage)
	case len(args) == 1 && (args[0] == "--all" || args[0] == "-a" || args[0] == "all"):
		fmt.Print(strings.TrimSuffix(usage, "Остальное — box help --all\n") + usageAll)
	case len(args) == 1:
		c, ok := findCommand(commands(), args[0])
		if !ok {
			return unknownCommand("box", args[0], commands())
		}
		fmt.Print(c.usage)
	default:
		return errors.New("использование: box help [--all | <команда>]")
	}
	return nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func agentNames(cfg *config.Config) []string {
	return slices.Sorted(maps.Keys(cfg.Agents))
}

func stateDir() string { return boxHome() + "/state" }
