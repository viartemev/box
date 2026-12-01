package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	"box/internal/auth"
	"box/internal/config"
	"box/internal/dns"
	"box/internal/keychain"
)

const serviceUsage = `box service — хосты и токены для агентов в песочнице

  box service list                     сервисы: хосты, переменная в VM, режимы, есть ли токен
  box service add <имя> --host H --description "что это" [--env VAR] [--header Authorization]
                  [--scheme Bearer] [--dns corp|public] [--mode box,task,machine|none] [--port 443] [--no-token]
                  [--also H2,H3]
                  [--token-command "команда"] [--user логин]
                                       завести сервис; токен потом: box login <имя>
                                       --no-token — хост без токена (зеркало пакетов, документация)
                                       --also — ещё хосты сервиса, без токена (CDN, хост загрузок)
                                       --token-command "gcloud auth print-access-token" — токен
                                       выдаёт команда на этом Mac при старте сессии, box login не нужен
                                       --user <логин> — Basic: агент шлёт base64(логин:токен)
  box service set <имя> [флаги add]    изменить сервис, заведённый через add: меняются только указанные флаги
  box service rm <имя>                 убрать сервис, заведённый через add
  box service enable <имя> [--mode box,task,machine]
                                       включить сервис в режимах, например встроенный crates,
                                       maven-central или github-releases (они выключены)
  box service disable <имя>            выключить то, что включил enable

Агент в VM видит сервис с токеном в ~/.box/services.md и в своих файлах инструкций.
Уже идущие сессии и машины изменений не видят: список хостов задаётся при старте VM.
`

var serviceCommands = []command{
	{name: "list", run: noArgs(serviceList)},
	{name: "add", run: func(a []string) error { return serviceAdd(a, false) }},
	{name: "set", run: func(a []string) error { return serviceAdd(a, true) }},
	{name: "rm", run: oneName("box service rm <имя>", serviceRemove)},
	{name: "enable", run: serviceEnable},
	{name: "disable", run: oneName("box service disable <имя>", serviceDisable)},
}

// servicesFile is where `box service add` keeps its services. Only this file is
// rewritten; box.yaml stays the user's.
func servicesFile() string { return filepath.Join(config.Dir(), "box.d", "services.yaml") }

var (
	// Stricter than the config's own check: what `add` creates follows the convention.
	upperEnvName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{1,40}$`)
)

// userServices is the content of the services file: the same entries as
// `services:` in box.yaml.
type userServices struct {
	Services map[string]config.Service `yaml:"services"`
}

// newService fills the defaults of an entry built from the flags of
// `box service add|set` and validates it. known are the names already taken:
// services and Keychain secrets (built-in or from other files). The service's
// secret is named after it, so a name like "claude" would hand the subscription
// token to the new host. noToken makes a host without a secret.
func newService(name string, svc config.Service, noToken bool, known map[string]bool, modes map[string]bool) (config.Service, error) {
	if !config.ServiceName.MatchString(name) {
		return svc, fmt.Errorf("имя сервиса: строчные латинские буквы, цифры и дефис, начинается с буквы: %q", name)
	}
	if known[name] {
		return svc, fmt.Errorf("имя %q занято: такой сервис или секрет уже есть (встроенный или из другого файла конфигурации); встроенный включается так: box service enable %s", name, name)
	}
	svc.Host = strings.ToLower(strings.TrimSpace(svc.Host))
	var also []string
	for _, h := range svc.Also {
		also = append(also, strings.ToLower(strings.TrimSpace(h)))
	}
	svc.Also = also
	if svc.Host == "" {
		return svc, errors.New("--host обязателен: имя хоста без схемы и пути (например sonar.example.corp)")
	}
	if strings.TrimSpace(svc.Description) == "" {
		return svc, errors.New("--description обязателен: по нему агент понимает, зачем сервис")
	}
	if strings.ContainsAny(svc.Description, "\r\n") || strings.Contains(svc.Description, "<!--") {
		return svc, errors.New("--description: одна строка без <!--, она попадает в инструкции агента")
	}
	if svc.DNS == "" {
		svc.DNS = "public"
	}
	if svc.DNS != "corp" && svc.DNS != "public" {
		return svc, errors.New("--dns: corp или public")
	}
	if svc.Port == 443 {
		svc.Port = 0
	}
	if noToken {
		if len(svc.TokenCommand) > 0 || svc.User != "" {
			return svc, errors.New("--token-command и --user — только для сервиса с токеном, а этот без токена (--no-token)")
		}
		svc.Secret, svc.Env, svc.Headers, svc.Scheme = "", "", nil, ""
	} else {
		if svc.Env == "" {
			svc.Env = strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_TOKEN"
		}
		if !upperEnvName.MatchString(svc.Env) {
			return svc, fmt.Errorf("--env: имя переменной ЗАГЛАВНЫМИ буквами, цифры и _: %q", svc.Env)
		}
		if strings.HasPrefix(svc.Env, "BOX_") || strings.HasPrefix(svc.Env, "MSB_") {
			return svc, fmt.Errorf("--env: префиксы BOX_ и MSB_ заняты box: %q", svc.Env)
		}
		if len(svc.Headers) == 0 {
			svc.Headers = []string{"Authorization"}
		}
		svc.Secret = name
	}
	if len(svc.Modes) == 0 {
		svc.Modes = []string{"box", "task", "machine"}
	}
	// An agent's own LLM: the agent brings it into every mode by itself, and no
	// other agent should get the key.
	if len(svc.Modes) == 1 && svc.Modes[0] == "none" {
		svc.Modes = nil
	}
	for _, m := range svc.Modes {
		if !modes[m] {
			return svc, fmt.Errorf("--mode: нет режима %q", m)
		}
	}
	// The same checks a hand-edited file gets on load.
	if errs := svc.Check(name); len(errs) > 0 {
		return svc, errors.New(strings.Join(errs, "\n"))
	}
	return svc, nil
}

// takenNames are the service and secret names a new service may not use.
func takenNames(cfg *config.Config) map[string]bool {
	known := map[string]bool{}
	for n, s := range cfg.Services {
		known[n] = true
		if s.Secret != "" {
			known[s.Secret] = true
		}
	}
	return known
}

// serviceFlags parses the name and the flags of box service add|set. given
// holds the flags typed on the command line: set replaces only those.
func serviceFlags(cmd string, args []string) (name string, in config.Service, given map[string]bool, noToken bool, err error) {
	fs := flag.NewFlagSet("service "+cmd, flag.ContinueOnError)
	var headers, modes, tokenCommand, also string
	fs.StringVar(&in.Host, "host", "", "хост сервиса, например sonar.example.corp")
	fs.StringVar(&in.Description, "description", "", "что это за сервис (видит агент)")
	fs.StringVar(&in.Env, "env", "", "переменная в VM (по умолчанию <ИМЯ>_TOKEN)")
	fs.StringVar(&headers, "header", "Authorization", "заголовки, куда подставляется токен (через запятую)")
	fs.StringVar(&in.Scheme, "scheme", "", "слово перед токеном в примере для агента (по умолчанию Bearer для Authorization)")
	fs.StringVar(&in.DNS, "dns", "public", "corp (внутренний) или public")
	fs.StringVar(&modes, "mode", "box,task,machine", "режимы, где сервис доступен; none — только агенту, у которого это LLM (box agents add --llm)")
	fs.IntVar(&in.Port, "port", 443, "порт; токен подставляется только на 443")
	fs.BoolVar(&noToken, "no-token", false, "хост без токена: только доступ из VM")
	fs.StringVar(&also, "also", "", "ещё хосты сервиса через запятую: тот же порт и DNS, без токена")
	fs.StringVar(&tokenCommand, "token-command", "", "команда на этом Mac, которая печатает токен (без shell); пустая в set — снова токен из Keychain")
	fs.StringVar(&in.User, "user", "", "логин для Basic (не секрет): агент шлёт Authorization: Basic base64(логин:токен)")
	if name, err = nameAndFlags(fs, args, fmt.Sprintf(`box service %s <имя> --host H --description "…" (значения с пробелами — в кавычках)`, cmd)); err != nil {
		return
	}
	in.Headers = splitList(headers)
	in.Modes = splitList(modes)
	in.Also = splitList(also)
	if in.TokenCommand, err = commandWords(tokenCommand); err != nil {
		return name, in, nil, false, err
	}
	if len(in.TokenCommand) > 0 {
		in.Auth = auth.Command
	}
	given = map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	// A login makes sense with Basic only.
	if in.User != "" && !given["scheme"] {
		in.Scheme = "Basic"
	}
	return name, in, given, noToken, nil
}

// commandWords splits --token-command into argv, like --command of agents add.
// It runs without a shell, so quotes, variables, pipes and ~ would reach the
// program as they are: they are refused with a hint instead of failing at
// session start.
func commandWords(s string) ([]string, error) {
	words := strings.Fields(s)
	if len(words) == 0 {
		return nil, nil
	}
	for _, w := range words {
		if strings.ContainsAny(w, "|&;<>$`'\"\\") || strings.HasPrefix(w, "~") {
			return nil, fmt.Errorf("--token-command: недопустимое слово %q — команда идёт без shell (без кавычек, $, | и ~). Сложную команду положите в скрипт и укажите полный путь к нему", w)
		}
	}
	return words, nil
}

// setFlags is the entry of box service set: old with the given flags replaced.
func setFlags(old, in config.Service, given map[string]bool) config.Service {
	svc := old
	for name := range given {
		switch name {
		case "host":
			svc.Host = in.Host
		case "description":
			svc.Description = in.Description
		case "env":
			svc.Env = in.Env
		case "header":
			svc.Headers = in.Headers
		case "scheme":
			svc.Scheme = in.Scheme
		case "dns":
			svc.DNS = in.DNS
		case "mode":
			svc.Modes = in.Modes
		case "port":
			svc.Port = in.Port
		case "also":
			svc.Also = in.Also
		case "token-command":
			svc.TokenCommand, svc.Auth = in.TokenCommand, in.Auth
		case "user":
			svc.User = in.User
			switch {
			case given["scheme"]:
			case in.User != "":
				svc.Scheme = in.Scheme
			case strings.EqualFold(svc.Scheme, "Basic"):
				// --user "" leaves Basic without a login: the agent would be told
				// to send "Basic $TOKEN", which no server takes.
				svc.Scheme = ""
			}
		}
	}
	// --no-token drops what only a token needs.
	if given["no-token"] {
		if svc.User != "" && strings.EqualFold(svc.Scheme, "Basic") {
			svc.Scheme = ""
		}
		svc.TokenCommand, svc.User = nil, ""
		if svc.Auth == auth.Command {
			svc.Auth = ""
		}
	}
	return svc
}

// serviceAdd creates a service, or with set changes one created earlier: only
// the flags given on the command line replace the stored values.
func serviceAdd(args []string, set bool) error {
	cmd := "add"
	if set {
		cmd = "set"
	}
	name, in, given, noToken, err := serviceFlags(cmd, args)
	if err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	modeSet := map[string]bool{}
	for m := range cfg.Modes {
		modeSet[m] = true
	}
	file := servicesFile()
	var svc config.Service
	cfg, err = updateServices(file, func(u userServices) error {
		old, exists := u.Services[name]
		exists = exists && added(old)
		// Under the lock: a name taken meanwhile (another box service add, box
		// pi import, an edit of box.yaml) must count.
		cur, err := config.Load()
		if err != nil {
			return err
		}
		known := takenNames(cur)
		switch {
		case set && !exists:
			return fmt.Errorf("сервис %q заведён не через box service add (встроенные и из box.yaml правятся в конфиге)", name)
		case set:
			// Its own name and secret are taken by itself.
			delete(known, name)
			svc = setFlags(old, in, given)
			noToken = noToken || old.Secret == ""
			// A service kept out of every mode (--mode none, box service
			// disable) stays out: the default modes are for add.
			if len(svc.Modes) == 0 {
				svc.Modes = []string{"none"}
			}
		case exists:
			return fmt.Errorf("сервис %q уже есть; изменить: box service set %s …", name, name)
		default:
			svc = in
		}
		if svc, err = newService(name, svc, noToken, known, modeSet); err != nil {
			return err
		}
		u.Services[name] = svc
		return nil
	})
	if err != nil {
		return err
	}
	if err := ensureDNS(cfg); err != nil {
		return fmt.Errorf("DNS-резолвер: %w (box setup)", err)
	}
	what := "добавлен"
	if set {
		what = "изменён"
	}
	fmt.Fprintf(os.Stderr, "box: сервис %s %s (%s)\n", name, what, file)
	switch {
	case svc.Secret == "":
		fmt.Fprintf(os.Stderr, "  без токена: из VM доступен %s:%d, режимы: %s\n", svc.Host, svc.TCPPort(), strings.Join(svc.Modes, ", "))
	case len(svc.TokenCommand) > 0:
		fmt.Fprintf(os.Stderr, "  токен: при каждом старте сессии box выполнит на этом Mac: %s (box login не нужен)\n", strings.Join(svc.TokenCommand, " "))
	case !set:
		fmt.Fprintf(os.Stderr, "  дальше: box login %s   — вставьте токен\n", name)
	}
	if svc.Secret != "" {
		fmt.Fprintf(os.Stderr, "  агент увидит: $%s → https://%s (%s), режимы: %s\n", svc.Env, svc.Host, svc.AuthExample(), strings.Join(svc.Modes, ", "))
	}
	if len(svc.Also) > 0 {
		fmt.Fprintf(os.Stderr, "  ещё хосты, без токена: %s\n", strings.Join(svc.Also, ", "))
	}
	fmt.Fprintln(os.Stderr, runningNote)
	return nil
}

// ensureDNS brings the resolver up to date with the services; tests replace
// it, the real one reinstalls the LaunchAgent.
var ensureDNS = dns.EnsureCurrent

const runningNote = "  уже идущие сессии и машины изменение не увидят: перезапустите их"

// added tells a service created by `box service add` from an entry that only
// overlays a service defined elsewhere (box service enable writes modes alone).
func added(s config.Service) bool { return s.Host != "" }

func serviceRemove(name string) error {
	file := servicesFile()
	cfg, err := updateServices(file, func(u userServices) error {
		if s, ok := u.Services[name]; !ok || !added(s) {
			return fmt.Errorf("сервис %q заведён не через box service add (встроенные и из box.yaml убирайте в конфиге, выключить: box service disable %s)", name, name)
		}
		delete(u.Services, name)
		return nil
	})
	if err != nil {
		return err
	}
	if err := ensureDNS(cfg); err != nil {
		return fmt.Errorf("DNS-резолвер: %w (box setup)", err)
	}
	fmt.Fprintf(os.Stderr, "box: сервис %s убран. Токен остался в Keychain: box logout %s\n", name, name)
	fmt.Fprintln(os.Stderr, runningNote)
	return nil
}

// errUnchanged stops updateServices when there is nothing to write.
var errUnchanged = errors.New("без изменений")

// serviceEnable puts a service into modes through its own modes list in the
// services file. This is how the built-in presets (crates, maven-central…) are turned
// on: they are in no mode until then.
func serviceEnable(args []string) error {
	fs := flag.NewFlagSet("service enable", flag.ContinueOnError)
	modes := fs.String("mode", "box,task,machine", "режимы, где сервис доступен")
	name, err := nameAndFlags(fs, args, "box service enable <имя> [--mode box,task,machine]")
	if err != nil {
		return err
	}
	list := splitList(*modes)
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if _, ok := cfg.Services[name]; !ok {
		return fmt.Errorf("нет сервиса %q (все сервисы: box service list)", name)
	}
	// The same rule as `add --mode none`: an agent's own LLM key goes to that
	// agent only, never into every session of a mode.
	if cfg.LLMServices()[name] {
		return fmt.Errorf("%s — LLM агента: агент сам приносит его в сессию, другим агентам его ключ не нужен", name)
	}
	if len(list) == 0 {
		return errors.New("--mode: нужен хотя бы один режим; выключить: box service disable " + name)
	}
	for _, m := range list {
		if _, ok := cfg.Modes[m]; !ok {
			return fmt.Errorf("--mode: нет режима %q", m)
		}
	}
	file := servicesFile()
	cfg, err = updateServices(file, func(u userServices) error {
		setOwnModes(u, name, list)
		return nil
	})
	if err != nil {
		return err
	}
	svc := cfg.Services[name]
	fmt.Fprintf(os.Stderr, "box: сервис %s включён, режимы: %s (%s)\n", name, strings.Join(modesOf(cfg, name), ", "), file)
	fmt.Fprintf(os.Stderr, "  из VM доступны: %s, порт %d\n", strings.Join(svc.Hosts(), ", "), svc.TCPPort())
	if svc.Secret != "" {
		fmt.Fprintf(os.Stderr, "  токен на %s: box login %s, если ещё не вставлен\n", svc.Host, svc.Secret)
	}
	fmt.Fprintln(os.Stderr, runningNote)
	return nil
}

// serviceDisable takes back what enable did: the service's own modes in the
// services file. Modes given in box.yaml or the built-in config stay.
func serviceDisable(name string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if _, ok := cfg.Services[name]; !ok {
		return fmt.Errorf("нет сервиса %q (все сервисы: box service list)", name)
	}
	file := servicesFile()
	next, err := updateServices(file, func(u userServices) error {
		if len(u.Services[name].Modes) == 0 {
			return errUnchanged
		}
		setOwnModes(u, name, nil)
		return nil
	})
	elsewhere := fmt.Sprintf("заданы в конфиге (встроенном или box.yaml): modes.<режим>.services или services.%s.modes", name)
	switch {
	case errors.Is(err, errUnchanged):
		if m := modesOf(cfg, name); len(m) > 0 {
			return fmt.Errorf("сервис %s включён не через box service enable: режимы %s %s", name, strings.Join(m, ", "), elsewhere)
		}
		fmt.Fprintf(os.Stderr, "box: сервис %s уже выключен\n", name)
		return nil
	case err != nil:
		return err
	}
	if m := modesOf(next, name); len(m) > 0 {
		fmt.Fprintf(os.Stderr, "box: режимы из %s убраны, но сервис %s остаётся в режимах %s: они %s\n", file, name, strings.Join(m, ", "), elsewhere)
	} else {
		fmt.Fprintf(os.Stderr, "box: сервис %s выключен (%s)\n", name, file)
	}
	fmt.Fprintln(os.Stderr, runningNote)
	return nil
}

// setOwnModes writes services.<name>.modes in the services file. An entry that
// holds nothing else is an overlay of enable alone and goes away with its modes.
func setOwnModes(u userServices, name string, modes []string) {
	s := u.Services[name]
	s.Modes = modes
	if reflect.ValueOf(s).IsZero() {
		delete(u.Services, name)
		return
	}
	u.Services[name] = s
}

// serviceState is the modes column of box service list: where the service is
// available, or why it is in no mode.
func serviceState(cfg *config.Config, name string) string {
	modes := modesOf(cfg, name)
	if slices.Contains(cfg.Docker.Services, name) {
		modes = append(modes, "--docker")
	}
	switch {
	case len(modes) > 0:
		return strings.Join(modes, ",")
	case cfg.LLMServices()[name]:
		return "LLM агента"
	}
	return "выключен"
}

func serviceList() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(cfg.Services))
	for n := range cfg.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	off := false
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "СЕРВИС\tХОСТ\tЕЩЁ ХОСТЫ\tПЕРЕМЕННАЯ\tРЕЖИМЫ\tТОКЕН\tОПИСАНИЕ")
	for _, n := range names {
		svc := cfg.Services[n]
		token := "—"
		switch {
		case svc.Secret != "" && !svc.InKeychain() && len(svc.TokenCommand) > 0:
			token = "от команды " + svc.TokenCommand[0]
		case svc.Secret != "":
			token = "нет (box login " + svc.Secret + ")"
			if ok, err := keychain.Exists(svc.Secret); err != nil {
				token = "ошибка: " + err.Error()
			} else if ok {
				token = "есть"
			}
		}
		host := svc.Host
		if svc.TCPPort() != 443 {
			host = fmt.Sprintf("%s:%d", svc.Host, svc.Port)
		}
		state := serviceState(cfg, n)
		off = off || state == "выключен"
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", n, host, dash(strings.Join(svc.Also, ",")), dash(svc.Env), state, token, svc.Description)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if off {
		fmt.Println("\nВыключенный сервис включается так: box service enable <имя> --mode box,task")
	}
	return nil
}

// modesOf lists the modes a service is available in: its own modes list plus
// the modes whose services list names it.
func modesOf(cfg *config.Config, name string) []string {
	set := map[string]bool{}
	for _, m := range cfg.Services[name].Modes {
		set[m] = true
	}
	for m, mode := range cfg.Modes {
		for _, s := range mode.Services {
			if s == name {
				set[m] = true
			}
		}
	}
	var out []string
	for m := range set {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// updateServices applies change to the services file and loads the whole config.
func updateServices(file string, change func(userServices) error) (*config.Config, error) {
	return updateBoxd(file, "# Сервисы из box service add и режимы из box service enable. Можно править руками: формат тот же, что services: в box.yaml.\n",
		func(u *userServices) error { return change(*u) })
}

// updateConfigFile rewrites one of box's own files in box.d and returns the
// whole config. The result is checked as a whole config before anything is
// written: if it is invalid (a variable taken by another service, a mode still
// naming a removed service), the file stays as it was. A broken config would
// stop every box command, the one that fixes it included.
func updateConfigFile(file string, change func(old []byte) ([]byte, error)) (*config.Config, error) {
	unlock, err := config.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	old, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	out, err := change(old)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadWith(map[string][]byte{filepath.Base(file): out})
	if err != nil {
		return nil, fmt.Errorf("%w\n%s не изменён", err, file)
	}
	if bytes.Equal(out, old) {
		return cfg, nil
	}
	return cfg, writeFileAtomic(file, out)
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// A unique temporary name: two box commands at once must not write one file.
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}
