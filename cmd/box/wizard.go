package main

import (
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"box/internal/auth"
	"box/internal/config"
	"box/internal/dns"
	"box/internal/gitlab"
	"box/internal/keychain"
	"box/internal/sandbox"
)

const setupUsage = `box setup — настройка box: профиль, агенты и сервисы, токены

  box setup              в терминале — по шагам: кто вы (профиль: разработчик, аналитик),
                         с чем вы работаете (агенты и сервисы), входы и токены. Запускайте
                         снова, чтобы добавить сервис, сменить агента или ввести токен заново
  box setup --profile <роль|none>
                         профиль задан заранее (install.sh передаёт сюда BOX_PROFILE);
                         none — без профиля. Какие есть: box profile
  box setup --refresh    без вопросов (так же без терминала): тот же профиль с теми же
                         сервисами, корпоративный CA, DNS-резолвер, пересборка уже
                         собранных образов и проверка (box upgrade, install.sh из cron)
`

func setupCommand(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	profile := fs.String("profile", "", "роль профиля; none — без профиля")
	refresh := fs.Bool("refresh", false, "без вопросов: тот же профиль, CA, DNS, образы")
	if _, err := parseFlags(fs, args, 0); err != nil {
		return err
	}
	var profileArg *string
	if flagsSet(fs)["profile"] {
		profileArg = profile
	}
	if *refresh || !isTerminal() {
		return setupRefresh(profileArg)
	}
	return setupWizard(profileArg)
}

// noProfile is what --profile takes for "no profile"; an empty value too
// (BOX_PROFILE= ./install.sh).
func noProfile(arg *string) bool { return arg != nil && (*arg == "" || *arg == "none") }

// installedProfileInfo reads the installed profile; ok is false without one.
func installedProfileInfo() (p installedProfile, ok bool) {
	data, err := os.ReadFile(config.ProfilePath())
	if err != nil {
		return p, false
	}
	p, err = parseProfile(data)
	return p, err == nil
}

// setupRefresh brings an installed box up to date without a question: the
// same profile with the same services, the CA, the DNS resolver, the images
// already built. Each step runs even if another failed.
func setupRefresh(profileArg *string) error {
	var errs []string
	fail := func(step string, err error) {
		errs = append(errs, step+": "+err.Error())
		fmt.Fprintf(os.Stderr, "box: %s: %v\n", step, err)
	}
	caDomain := ""
	if cat, err := activeCatalog(); err != nil {
		fail("профиль", err)
	} else {
		caDomain = cat.caDomain
		p, ok := installedProfileInfo()
		name := p.role
		if profileArg != nil {
			name = *profileArg
		}
		switch {
		case noProfile(profileArg):
			fmt.Fprintln(os.Stderr, "box: профиль не задан (--profile none): не трогаю")
		case name == "":
			fmt.Fprintln(os.Stderr, "box: профиль не выбран: box setup в терминале")
		default:
			r, err := cat.role(name)
			if err != nil {
				fail("профиль", err)
				break
			}
			// The same role keeps the services chosen for it; a new one brings its own.
			var chosen []string
			if ok && p.role == r.name {
				chosen = slices.DeleteFunc(slices.Clone(p.services), func(s string) bool { return !slices.Contains(cat.names(), s) })
				if chosen == nil {
					chosen = []string{}
				}
			}
			if _, _, err := installProfile(cat, r, chosen, time.Now()); err != nil {
				fail("профиль", err)
			}
		}
	}
	if cfg, err := config.Load(); err == nil {
		if note, err := ensureCorpCA(cfg, caDomain); err != nil {
			fail("корпоративный CA", err)
		} else if note != "" {
			fmt.Fprintln(os.Stderr, "box: корпоративный CA:", note)
		}
		// microsandbox из пакета (brew) лежит рядом с box: копируем туда, где
		// microsandbox согласен работать, — в каталог пользователя.
		if copied, err := sandbox.EnsureMsb(); err != nil {
			fail("microsandbox", err)
		} else if copied {
			fmt.Fprintln(os.Stderr, "box: microsandbox поставлен в", sandbox.MsbHome())
		}
		// Images before the check: doctor reports images built by another box.
		if dockerUp() {
			if err := imagesBuild(cfg, nil); err != nil {
				fail("образы", err)
			}
		} else {
			fmt.Fprintln(os.Stderr, "box: Docker не запущен: образы соберутся при первом запуске агента (или box images build)")
		}
	}
	if err := setup(); err != nil {
		fail("DNS-резолвер и проверка", err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("не всё получилось:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

func dockerUp() bool {
	docker, err := exec.LookPath("docker")
	return err == nil && exec.Command(docker, "info").Run() == nil
}

func setupWizard(profileArg *string) error {
	fmt.Fprintf(os.Stderr, "\n%sНастройка box%s  %sпрервать — Ctrl-C, продолжить потом — box setup%s\n\n", ansiBold, ansiReset, ansiDim, ansiReset)
	installed, hasInstalled := installedProfileInfo()
	cat, err := activeCatalog()
	if err != nil {
		return err
	}

	// 1. The profile: who the person is. nil is no profile (--profile none).
	var r *role
	switch {
	case noProfile(profileArg):
	case profileArg != nil:
		if r, err = cat.role(*profileArg); err != nil {
			return err
		}
	default:
		if r, err = askRole(cat, installed, hasInstalled); err != nil {
			return err
		}
	}

	// A config that does not load yet may be what the profile is about to fix.
	cfg, err := config.Load()
	if err != nil && r == nil {
		return err
	}

	// 2. What the person works with.
	agents, services, err := askWork(cfg, cat, r, installed, hasInstalled)
	if err != nil {
		return err
	}

	var problems []string
	problem := func(step string, err error) {
		problems = append(problems, step+": "+err.Error())
		fmt.Fprintf(os.Stderr, "  %s✗%s %s: %v\n", ansiRed, ansiReset, step, err)
	}
	ok := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "  %s✓%s %s\n", ansiGreen, ansiReset, fmt.Sprintf(format, a...))
	}
	fmt.Fprintln(os.Stderr)
	switch {
	case r != nil:
		if _, _, err := installProfile(cat, r, services, time.Now()); err != nil {
			return err
		}
		ok("профиль %s: %s", r.title, cmpList(titlesOf(cat, services), "без сервисов"))
	case hasInstalled:
		if err := removeProfile(); err != nil {
			problem("профиль", err)
		} else {
			ok("профиль %s убран", installed.role)
		}
	}
	if cfg, err = config.Load(); err != nil {
		return err
	}
	// A new role brings its default agent; otherwise the default stays while it is chosen.
	newRole := r != nil && (!hasInstalled || installed.role != r.name)
	if len(agents) > 0 && (newRole || !slices.Contains(agents, cfg.DefaultAgent)) {
		first := agents[0]
		if r != nil {
			for _, a := range r.agents {
				if slices.Contains(agents, a) {
					first = a
					break
				}
			}
		}
		if first != cfg.DefaultAgent {
			if next, err := updateAgents(func(u *userAgents) error { u.DefaultAgent = first; return nil }); err != nil {
				problem("агент по умолчанию", err)
			} else {
				cfg = next
				ok("агент по умолчанию — %s", first)
			}
		}
	}
	caDomain := cat.caDomain
	if note, err := ensureCorpCA(cfg, caDomain); err != nil {
		problem("корпоративный CA", err)
	} else if note != "" {
		ok("корпоративный CA (%s)", note)
	}
	if _, err := sandbox.Msb(); err != nil {
		problem("microsandbox", err)
	} else if err := dns.Install(cfg); err != nil {
		problem("DNS-резолвер", err)
	} else {
		ok("DNS-резолвер")
	}
	images, imageErr := startImages(cfg, agents)
	if imageErr != nil {
		problem("образы", imageErr)
	}

	// 3. Logins and tokens.
	fmt.Fprintf(os.Stderr, "\n%sВходы и токены%s  %sтокены хранятся в Keychain, в песочницу попадают только заглушки%s\n", ansiBold, ansiReset, ansiDim, ansiReset)
	later := map[string]string{} // agent:<name>, service:<name> → its secret, when skipped
	withLogin := agents
	if slices.Contains(agents, "pi") {
		if next := piProvidersStep(cfg); next != nil {
			cfg = next
		}
		// pi that starts on a provider's model needs that key, not the Claude subscription.
		if p, _ := piDefault(); p != "" && p != "anthropic" {
			withLogin = slices.DeleteFunc(slices.Clone(agents), func(n string) bool { return n == "pi" })
			if svc := cfg.Services["pi-"+p]; svc.Secret != "" {
				if has, err := hasToken(svc); err == nil && !has {
					later["agent:pi"] = svc.Secret
				}
			}
		}
	}
	for _, l := range loginsOf(cfg, withLogin, services) {
		if !loginStep(cfg, l) {
			for _, k := range l.keys {
				later[k] = l.secret
			}
		}
	}

	// 4. Ready.
	fmt.Fprintln(os.Stderr)
	if images != nil {
		fmt.Fprintf(os.Stderr, "  образы: %s… ", strings.Join(images.names, ", "))
		if err := <-images.done; err != nil {
			fmt.Fprintln(os.Stderr)
			problem("образы", fmt.Errorf("%v (лог: %s); повторить: box images build", err, images.log))
		} else {
			fmt.Fprintf(os.Stderr, "%s✓%s\n", ansiGreen, ansiReset)
		}
	}
	fmt.Fprintf(os.Stderr, "\n%sИтог настройки%s\n", ansiBold, ansiReset)
	line := func(key, title string) {
		if secret, ok := later[key]; ok {
			fmt.Fprintf(os.Stderr, "  %s○%s %-14s %sвход позже: box login %s%s\n", ansiDim, ansiReset, title, ansiDim, secret, ansiReset)
		} else {
			fmt.Fprintf(os.Stderr, "  %s✓%s %s\n", ansiGreen, ansiReset, title)
		}
	}
	for _, name := range agents {
		line("agent:"+name, titleOf(cfg.Agents[name].Description, name))
	}
	for _, name := range services {
		line("service:"+name, titleOf(cfg.Services[name].Description, name))
	}
	return setupNext(os.Stderr, agents, cfg.DefaultAgent, later, problems)
}

func setupNext(out io.Writer, agents []string, defaultAgent string, later map[string]string, problems []string) error {
	if len(problems) > 0 {
		return fmt.Errorf("настройка не завершена:\n  %s\nПосле исправления: box setup", strings.Join(problems, "\n  "))
	}
	if len(agents) == 0 {
		fmt.Fprintln(out, "Выберите агента для первого вопроса: box setup")
		return nil
	}
	if secret := later["agent:"+defaultAgent]; secret != "" {
		fmt.Fprintf(out, "Для первого вопроса войдите в аккаунт агента: box login %s\n", secret)
		return nil
	}
	fmt.Fprintln(out, `Первый вопрос: в папке проекта запустите box ask "как устроен проект?"`)
	return nil
}

func plural(n int, one, few, many string) string {
	switch {
	case n%10 == 1 && n%100 != 11:
		return one
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14):
		return few
	}
	return many
}

const ansiRed = "\x1b[31m"

func cmpList(items []string, empty string) string {
	if len(items) == 0 {
		return empty
	}
	return strings.Join(items, ", ")
}

// titleOf is the short name of an agent or a service: its description up to
// the first colon or comma ("GitLab: репозитории…" → GitLab).
func titleOf(description, name string) string {
	t, _, _ := strings.Cut(description, ":")
	t, _, _ = strings.Cut(t, ",")
	if t = strings.TrimSpace(t); t == "" {
		return name
	}
	return t
}

// restOf is the description after the title.
func restOf(description string) string {
	i := strings.IndexAny(description, ":,")
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(description[i+1:])
}

func titlesOf(c *catalog, names []string) []string {
	var out []string
	for _, s := range c.services {
		if slices.Contains(names, s.name) {
			out = append(out, titleOf(s.svc.Description, s.name))
		}
	}
	return out
}

// askRole asks who the person is: the role decides which agents and services
// are marked in the next step.
func askRole(c *catalog, installed installedProfile, hasInstalled bool) (*role, error) {
	var items []choice
	cur := 0
	for i, r := range c.roles {
		if hasInstalled && installed.role == r.name {
			cur = i
		}
		items = append(items, choice{label: r.title, note: r.description})
	}
	i, err := pickOne("Кто вы?", items, cur)
	if err != nil {
		return nil, cancelled(err)
	}
	return &c.roles[i], nil
}

func cancelled(err error) error {
	if errors.Is(err, errCancelled) {
		return errors.New("настройка прервана, ничего не изменено; продолжить: box setup")
	}
	return err
}

// askWork asks for the agents and the catalog's services. The marks start from
// the role and what is already there: the role's agents whose CLI is on this
// machine (its first agent in any case) and agents whose image is built; the
// services chosen before for this role, the role's own for a new one, and those
// with a token in the Keychain. r is nil without a profile: agents only.
func askWork(cfg *config.Config, c *catalog, r *role, installed installedProfile, hasInstalled bool) (agents, services []string, err error) {
	if cfg == nil {
		cfg, err = config.Builtin()
		if err != nil {
			return nil, nil, err
		}
	}
	loaded, _, _ := loadedImages(cfg)
	var items []choice
	var on []bool
	var keys []string
	items = append(items, choice{label: "Агенты", header: true})
	on, keys = append(on, false), append(keys, "")
	for _, name := range sortedAgentNames(cfg) {
		a := cfg.Agents[name]
		found := len(a.Command) > 0 && lookPath(a.Command[0])
		note := restOf(a.Description)
		st := loginState(cfg, name)
		switch {
		case st.ready && cfg.Services[a.LLM].Secret != "":
			note += " · вход есть"
		case found || st.onMac:
			note += " · найден на этом компьютере"
		}
		inRole := r == nil || slices.Contains(r.agents, name)
		first := r != nil && r.agents[0] == name
		items = append(items, choice{label: titleOf(a.Description, name), note: note})
		on = append(on, inRole && (found || st.onMac || first) || slices.Contains(loaded, name))
		keys = append(keys, "agent:"+name)
	}
	if r != nil {
		items = append(items, choice{label: "Сервисы", header: true})
		on, keys = append(on, false), append(keys, "")
		same := hasInstalled && installed.role == r.name
		for _, s := range c.services {
			note := s.svc.Host
			mark := slices.Contains(r.services, s.name)
			if same {
				mark = slices.Contains(installed.services, s.name)
			}
			if s.svc.Secret != "" {
				if has, err := keychain.Exists(s.svc.Secret); err == nil && has {
					note += " · токен есть"
				}
			}
			if d := restOf(s.svc.Description); d != "" {
				note += " · " + d
			}
			items = append(items, choice{label: titleOf(s.svc.Description, s.name), note: note})
			on = append(on, mark)
			keys = append(keys, "service:"+s.name)
		}
	}
	for {
		fmt.Fprintln(os.Stderr)
		marked, err := pickMany("С чем вы работаете?", items, on)
		if err != nil {
			return nil, nil, cancelled(err)
		}
		agents, services = nil, []string{}
		for i, k := range keys {
			if !marked[i] {
				continue
			}
			if n, ok := strings.CutPrefix(k, "agent:"); ok {
				agents = append(agents, n)
			} else if n, ok := strings.CutPrefix(k, "service:"); ok {
				services = append(services, n)
			}
		}
		if len(agents) > 0 || !confirm("Не выбран ни один агент — в песочнице некого будет запускать. Выбрать?") {
			return agents, services, nil
		}
		on = marked
	}
}

func lookPath(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// removeProfile takes the profile out, if the config stays valid
// without it (box.yaml may tune a profile service).
func removeProfile() error {
	if _, err := config.LoadWith(map[string][]byte{config.ProfileFile: nil}); err != nil {
		return fmt.Errorf("без профиля конфиг не загрузится, профиль оставлен: %w", err)
	}
	return os.Remove(config.ProfilePath())
}

// loginItem is a secret to set up and what it is for.
type loginItem struct {
	title  string
	about  string // what the login is, for an agent: "подписка Claude Pro/Max"
	secret string
	svc    config.Service
	keys   []string // agent:<name>, service:<name> — the lines of the summary
}

// loginsOf lists the secrets of the chosen agents (their LLMs) and services,
// once each: pi and Claude Code share the Claude subscription.
func loginsOf(cfg *config.Config, agents, services []string) []loginItem {
	var out []loginItem
	add := func(title, about string, svc config.Service, key string) {
		if svc.Secret == "" {
			return
		}
		for i := range out {
			if out[i].secret == svc.Secret {
				out[i].title += ", " + title
				out[i].keys = append(out[i].keys, key)
				return
			}
		}
		out = append(out, loginItem{title: title, about: about, secret: svc.Secret, svc: loginService(cfg, svc), keys: []string{key}})
	}
	for _, name := range agents {
		a := cfg.Agents[name]
		add(titleOf(a.Description, name), restOf(a.Description), cfg.Services[a.LLM], "agent:"+name)
	}
	for _, name := range services {
		add(titleOf(cfg.Services[name].Description, name), "", cfg.Services[name], "service:"+name)
	}
	return out
}

// loginService is the service that knows how to get the secret: pi's LLM
// shares the Claude subscription token, and the way to it (claude setup-token,
// its pattern and hint) is written on Claude Code's service.
func loginService(cfg *config.Config, svc config.Service) config.Service {
	best := svc
	for _, other := range servicesOfSecret(cfg, svc.Secret) {
		if other.Auth != svc.Auth {
			continue
		}
		if len(best.LoginCommand) == 0 && len(other.LoginCommand) > 0 {
			best.LoginCommand = other.LoginCommand
		}
		best.TokenPattern = cmp.Or(best.TokenPattern, other.TokenPattern)
		best.LoginHint = cmp.Or(best.LoginHint, other.LoginHint)
		best.TokenURL = cmp.Or(best.TokenURL, other.TokenURL)
	}
	return best
}

// loginStep sets up one secret; false means it was left for later.
func loginStep(cfg *config.Config, l loginItem) bool {
	const done = true
	if has, err := hasToken(l.svc); err == nil && has {
		fmt.Fprintf(os.Stderr, "\n  %s✓%s %s — вход уже есть %s(заново: box login %s)%s\n", ansiGreen, ansiReset, l.title, ansiDim, l.secret, ansiReset)
		return done
	}
	fmt.Fprintf(os.Stderr, "\n  %s%s%s", ansiBold, l.title, ansiReset)
	if l.about != "" {
		fmt.Fprintf(os.Stderr, " %s— %s%s", ansiDim, l.about, ansiReset)
	} else {
		fmt.Fprintf(os.Stderr, " → %s", l.svc.Host)
	}
	fmt.Fprintln(os.Stderr)
	skip := func() bool {
		fmt.Fprintf(os.Stderr, "    %sпозже: box login %s%s\n", ansiDim, l.secret, ansiReset)
		return false
	}
	width := termWidth()
	var driver auth.Driver
	if l.svc.Auth != "" {
		var err error
		if driver, err = auth.Get(l.svc.Auth); err != nil {
			fmt.Fprintln(os.Stderr, "   ", err)
			return skip()
		}
	}
	importLogin := func() bool {
		msg, err := driver.Login(kcStore{}, l.secret, auth.Params{Command: l.svc.TokenCommand}, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "    %s✗%s %v\n", ansiRed, ansiReset, err)
			return false
		}
		fmt.Fprintf(os.Stderr, "    %s✓%s %s\n", ansiGreen, ansiReset, strings.ReplaceAll(msg, "\n", "\n    "))
		return true
	}
	if l.svc.Auth != "" && driver.Found != nil && driver.Found() &&
		confirm(fmt.Sprintf("    На этом компьютере уже есть вход (%s). Забрать его в box?", l.title)) && importLogin() {
		return done
	}
	if cmd := l.svc.LoginCommand; len(cmd) > 0 {
		run := strings.Join(cmd, " ")
		switch {
		case !lookPath(cmd[0]):
			if l.svc.Auth == "" {
				fmt.Fprint(os.Stderr, wrap(fmt.Sprintf("Здесь нет %s: выполните %s там, где он есть, и вставьте токен сюда.", cmd[0], run), width, "    "))
			} else {
				fmt.Fprint(os.Stderr, wrap(fmt.Sprintf("Здесь нет %s: поставьте его и выполните %s, потом box login %s.", cmd[0], run, l.secret), width, "    "))
			}
		case confirm("    Запустить " + run + "?"):
			out, err := runLoginCommand(cmd, l.svc.TokenPattern != "")
			switch {
			case err != nil:
				fmt.Fprintf(os.Stderr, "    %s✗%s %s: %v\n", ansiRed, ansiReset, run, err)
			case l.svc.Auth != "":
				if importLogin() {
					return done
				}
			default:
				if token, err := tokenFrom(l.svc.TokenPattern, out); err != nil {
					fmt.Fprintf(os.Stderr, "    %s✗%s %s: %v\n", ansiRed, ansiReset, run, err)
				} else if err := storeLogin(cfg, l.secret, token, keychain.Set); err != nil {
					fmt.Fprintf(os.Stderr, "    %s✗%s %v\n", ansiRed, ansiReset, err)
				} else {
					fmt.Fprintf(os.Stderr, "    %s✓%s сохранён в Keychain\n", ansiGreen, ansiReset)
					return done
				}
			}
		}
	}
	if l.svc.Auth != "" {
		// A scheme's login is a file or a command, not something to paste.
		return skip()
	}
	if l.svc.LoginHint != "" && len(l.svc.LoginCommand) == 0 {
		// A login command's hint is about piping it into box login: here box runs it.
		fmt.Fprint(os.Stderr, wrap(l.svc.LoginHint, width, "    "))
	}
	if l.svc.TokenURL != "" {
		fmt.Fprintf(os.Stderr, "    создать: %s\n", l.svc.TokenURL)
	}
	for range 3 {
		raw, err := readHidden("    Токен (ввод скрыт, Enter — позже): ")
		if err != nil || strings.TrimSpace(raw) == "" {
			return skip()
		}
		token, err := tokenFrom(l.svc.TokenPattern, raw)
		if err == nil {
			err = storeLogin(cfg, l.secret, token, keychain.Set)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "    %s✗%s %s\n", ansiRed, ansiReset, strings.ReplaceAll(err.Error(), "\n", "\n    "))
			continue
		}
		fmt.Fprintf(os.Stderr, "    %s✓%s сохранён в Keychain\n", ansiGreen, ansiReset)
		return done
	}
	return skip()
}

// wrap breaks text into lines of the width at spaces, each with the indent.
func wrap(text string, width int, indent string) string {
	limit := max(width-len([]rune(indent))-1, 30)
	var b, line strings.Builder
	n := 0
	for _, w := range strings.Fields(text) {
		l := len([]rune(w))
		if n > 0 && n+1+l > limit {
			b.WriteString(indent + line.String() + "\n")
			line.Reset()
			n = 0
		}
		if n > 0 {
			line.WriteByte(' ')
			n++
		}
		line.WriteString(w)
		n += l
	}
	if n > 0 {
		b.WriteString(indent + line.String() + "\n")
	}
	return b.String()
}

// piProvidersStep sets up pi's models. Without providers of its own pi in the
// VM goes to Claude on the subscription. Providers set up for pi on this
// machine (~/.pi/agent/models.json) are shown first, with where their keys
// are, and carried over with the keys on one answer (box pi import); then the
// model pi starts with is chosen out of theirs and Claude. It returns the
// config with the providers, nil if nothing changed.
func piProvidersStep(cfg *config.Config) *config.Config {
	fmt.Fprintf(os.Stderr, "\n  %spi — модели%s\n", ansiBold, ansiReset)
	dim := func(text string) { fmt.Fprint(os.Stderr, ansiDim+wrap(text, termWidth(), "    ")+ansiReset) }
	var next *config.Config
	models := piHostModels()
	if _, err := os.Stat(models); err != nil {
		if len(cfg.Agents["pi"].Providers) == 0 {
			dim(fmt.Sprintf("pi в песочнице ходит в Claude по подписке. Других провайдеров у pi на этом компьютере нет (%s); "+
				"когда добавите их в pi, перенесите: box pi import.", config.PiModelsPath))
			return nil
		}
	} else if next = piImportStep(models, dim); next != nil {
		cfg = next
	}
	if len(cfg.Agents["pi"].Providers) == 0 {
		return next
	}
	fmt.Fprintln(os.Stderr)
	if o, ok := pickPiModel(cfg); !ok {
		dim("осталась " + piDefaultTitle() + "; сменить: box pi model")
	} else if err := setPiDefault(o.provider, o.model); err != nil {
		fmt.Fprintf(os.Stderr, "    %s✗%s %v\n", ansiRed, ansiReset, err)
	} else {
		fmt.Fprintf(os.Stderr, "    %s✓%s pi начнёт с %s\n", ansiGreen, ansiReset, piDefaultTitle())
		dim("Другая модель на одну сессию: box --agent pi -- --model <провайдер>/<модель>; в сессии — /model и Ctrl+P.")
	}
	return next
}

// piImportStep shows the providers of the host's models.json and carries them
// over, with the keys found in the file; keys that are not there are asked
// for. It returns the new config, nil if nothing was carried over.
func piImportStep(models string, dim func(string)) *config.Config {
	dim("Смотрю провайдеров в " + config.PiModelsPath + "…")
	plan, err := planPiImport(models)
	if err != nil {
		fmt.Fprintf(os.Stderr, "    %s✗%s %v\n", ansiRed, ansiReset, err)
		return nil
	}
	n := 0
	fromFile := false
	for _, p := range plan.Providers {
		n += len(piModelIDs(plan.Models, p.ID))
		fromFile = fromFile || p.keyState() == keyInFile
	}
	fmt.Fprintf(os.Stderr, "    %d %s, %d %s:\n", len(plan.Providers), plural(len(plan.Providers), "провайдер", "провайдера", "провайдеров"),
		n, plural(n, "модель", "модели", "моделей"))
	for _, p := range plan.Providers {
		fmt.Fprintf(os.Stderr, "      %-18s %-52s %s%s%s\n", p.ID, p.where(), ansiDim, p.keyState(), ansiReset)
	}
	for _, w := range plan.Warnings {
		dim("○ " + w)
	}
	question := "    Перенести их в песочницу?"
	if fromFile {
		question = "    Перенести их в песочницу вместе с ключами?"
	}
	if !confirm(question) {
		dim("позже: box pi import")
		return nil
	}
	cfg, err := plan.write()
	if err != nil {
		fmt.Fprintf(os.Stderr, "    %s✗%s %v\n", ansiRed, ansiReset, err)
		return nil
	}
	for _, p := range plan.Providers {
		switch p.keyState() {
		case keyInFile:
			if err := p.storeKey(); err != nil {
				fmt.Fprintf(os.Stderr, "    %s✗%s %s: %v\n", ansiRed, ansiReset, p.ID, err)
				continue
			}
			fmt.Fprintf(os.Stderr, "    %s✓%s %s — ключ сохранён в Keychain\n", ansiGreen, ansiReset, p.ID)
		case keyByHand:
			loginStep(cfg, loginItem{title: "pi: " + p.ID, secret: p.Service, svc: cfg.Services[p.Service]})
		default:
			fmt.Fprintf(os.Stderr, "    %s✓%s %s\n", ansiGreen, ansiReset, p.ID)
		}
	}
	return cfg
}

// taskFile holds the destination chosen on the first interactive task.
func taskFile() string { return filepath.Join(config.Dir(), "box.d", "task.yaml") }

type userTask struct {
	Task struct {
		ForkNamespace string `yaml:"fork_namespace,omitempty"`
		PushToProject bool   `yaml:"push_to_project,omitempty"`
	} `yaml:"task,omitempty"`
}

// chooseTaskTarget persists the destination only after an explicit choice.
func chooseTaskTarget(cfg *config.Config) (*config.Config, error) {
	names := cfg.ServicesOfKind("gitlab")
	if len(names) == 0 {
		return nil, errors.New("для box task подключите GitLab: box setup")
	}
	svc := cfg.Services[names[0]]
	user := ""
	if svc.Verify != "" && svc.Secret != "" {
		if token, err := keychain.Get(svc.Secret); err == nil {
			user, _ = verifyToken(gitlab.NewClient(cfg.DNS.Listen, svc.UpstreamCA), svc, token)
		}
	}
	fmt.Fprintln(os.Stderr)
	var items []choice
	var answers []string
	if user != "" {
		items = append(items, choice{label: "Форк в " + user, note: user + "/<проект>: MR из форка, его пайплайн без секретов проекта"})
		answers = append(answers, "user")
	}
	items = append(items,
		choice{label: "Форк в группе", note: "своя группа для форков агента"},
		choice{label: "Прямо в проект", note: "ветка agent/… в самом проекте: пайплайн MR — с секретами проекта"},
		choice{label: "Не сейчас", note: "отменить задачу и выбрать при следующем запуске"})
	answers = append(answers, "group", "project", "later")
	i, err := pickOne("Куда box task пушит ветку агента?", items, 0)
	if err != nil {
		return nil, err
	}
	var change func(*userTask) error
	switch answers[i] {
	case "user":
		change = func(u *userTask) error { u.Task.ForkNamespace = user; return nil }
	case "group":
		ns := strings.Trim(ask("    Группа GitLab для форков (например, ecom/agents): "), "/ ")
		if ns == "" || ns == noAnswer {
			return nil, errors.New("задача отменена: назначение для push не выбрано")
		}
		change = func(u *userTask) error { u.Task.ForkNamespace = ns; return nil }
	case "project":
		change = func(u *userTask) error { u.Task.PushToProject = true; return nil }
	default:
		return nil, errors.New("задача отменена: назначение для push не выбрано")
	}
	return updateBoxd(taskFile(), "# Куда box task пушит ветку агента. Можно править руками: формат тот же, что в box.yaml.\n", change)
}

// runLoginCommand runs a login command of the host in this terminal. With
// capture its output is also returned, to find the token in.
func runLoginCommand(argv []string, capture bool) (string, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	var out bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if capture {
		cmd.Stdout = io.MultiWriter(os.Stdout, &out)
	}
	err := cmd.Run()
	return out.String(), err
}

// backgroundImages is the build of the chosen agents' images, running while
// the person types tokens.
type backgroundImages struct {
	names []string
	log   string
	done  chan error
}

// startImages builds the images of the chosen agents that msb lacks or that
// an older box built. Other agents' images wait for their first session. nil
// when no build is needed.
func startImages(cfg *config.Config, agents []string) (*backgroundImages, error) {
	if len(agents) == 0 {
		return nil, nil
	}
	loaded, _, err := loadedImages(cfg)
	if err != nil {
		return nil, fmt.Errorf("проверка образов: %w (box doctor)", err)
	}
	var names []string
	for _, n := range agents {
		if !slices.Contains(loaded, n) || staleImage(cfg, cfg.Agents[n].Image) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	if !dockerUp() {
		return nil, fmt.Errorf("запустите Docker и выполните box images build %s", strings.Join(names, " "))
	}
	log := filepath.Join(stateDir(), "images.log")
	f, err := os.Create(log)
	if err != nil {
		return nil, fmt.Errorf("лог сборки %s: %w", log, err)
	}
	bg := &backgroundImages{log: log, done: make(chan error, 1)}
	for _, n := range names {
		bg.names = append(bg.names, cfg.Agents[n].Image)
	}
	fmt.Fprintf(os.Stderr, "  %s… образы собираются в фоне: %s (лог: %s)%s\n", ansiDim, strings.Join(bg.names, ", "), log, ansiReset)
	go func() {
		err := buildAgentImages(cfg, names, false, f)
		f.Close()
		bg.done <- err
	}()
	return bg, nil
}
