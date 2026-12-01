package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"time"

	"box/internal/auth"
	"box/internal/config"
	"box/internal/dns"
	"box/internal/gitlab"
	"box/internal/keychain"
)

func logout(args []string) error {
	if len(args) != 1 {
		return errors.New("использование: box logout <секрет>")
	}
	return keychain.Delete(args[0])
}

func rotate() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := dns.EnsureCurrent(cfg); err != nil {
		return fmt.Errorf("DNS-резолвер: %w (box setup)", err)
	}
	rotateGitLab(cfg)
	return nil
}

// rotateGitLab renews the agent's GitLab token at most once a day; failures only warn.
func rotateGitLab(cfg *config.Config) {
	// In name order, so that which service rotates a shared secret is the same
	// every time; one secret is rotated once, against one host.
	hostOf := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[name]
		if svc.Rotate != "gitlab-pat" || svc.Secret == "" {
			continue
		}
		if h, seen := hostOf[svc.Secret]; seen {
			if h != svc.Host {
				fmt.Fprintf(os.Stderr, "box: предупреждение: токен %s перевыпускают сервисы на %s и на %s — перевыпускаю только для %s\n", svc.Secret, h, svc.Host, h)
			}
			continue
		}
		hostOf[svc.Secret] = svc.Host
		if _, err := keychain.Get(svc.Secret); err != nil {
			continue
		}
		r := &gitlab.Rotator{
			Host: svc.Host, Secret: svc.Secret, Store: kcStore{}, AgentUser: svc.AgentUser,
			StateDir: stateDir(), Now: time.Now, Busy: otherSessionsRunning,
			Client: gitlabClient(cfg, svc),
		}
		changed, err := r.RotateIfDue()
		if err != nil {
			fmt.Fprintln(os.Stderr, "box: предупреждение:", err)
		} else if changed {
			fmt.Fprintf(os.Stderr, "box: токен %s перевыпущен на %d дней\n", svc.Secret, gitlab.LifetimeDays)
			if r.Interrupted {
				fmt.Fprintf(os.Stderr, "box: срок токена %s истекал, он перевыпущен при идущих сессиях: в них GitLab перестанет отвечать, пока их не перезапустить\n", svc.Secret)
			}
		}
		// VMs run (Busy, so the rotator knows the expiry) and the token was not
		// replaced: it is not due yet, or its rotation failed. The VMs hold it.
		if w := patWarning(svc.Secret, r.Expires, r.Now()); !changed && w != "" {
			fmt.Fprintln(os.Stderr, w)
		}
	}
}

// gitlabClient returns nil (the default client) for public hosts. The system
// resolver may not know the corporate zone; box's own does.
func gitlabClient(cfg *config.Config, svc config.Service) *http.Client {
	if svc.DNS != "corp" {
		return nil
	}
	return gitlab.NewClient(cfg.DNS.Listen, svc.UpstreamCA)
}

// checkGitLabLogin refuses to store a token that does not belong to an agent's
// account, for every rotated GitLab service using the secret: a personal PAT
// would be revoked by the next rotation. An unreachable GitLab only warns —
// rotation checks again before it revokes anything.
func checkGitLabLogin(cfg *config.Config, name, token string) error {
	for svcName, svc := range cfg.Services {
		if svc.Rotate != "gitlab-pat" || svc.Secret != name {
			continue
		}
		user, err := gitlab.CheckAgent(gitlabClient(cfg, svc), svc.Host, token, svc.AgentUser)
		switch {
		case errors.Is(err, gitlab.ErrUnreachable):
			fmt.Fprintf(os.Stderr, "box: предупреждение: %s не ответил, учётка не проверена (%v).\n"+
				"  Токен сохраняю; перед перевыпуском box проверит её снова.\n", svc.Host, err)
		case errors.Is(err, gitlab.ErrNotAgent):
			return fmt.Errorf("%v.\n  Не сохраняю: box перевыпускает этот токен раз в сутки, и личный PAT его владелец потерял бы,\n"+
				"  а агент работал бы с его правами. Нужен PAT учётки агента (%s<логин>).\n"+
				"  Если у учётки агента другое имя, укажите его в services.%s.agent_user в ~/.config/box/box.yaml", err, gitlab.AgentPrefix, svcName)
		case err != nil:
			return fmt.Errorf("%s: %w — токен не сохранён", svc.Host, err)
		default:
			fmt.Fprintf(os.Stderr, "box: токен учётки %s на %s\n", user, svc.Host)
		}
	}
	return nil
}

type kcStore struct{}

func (kcStore) Get(n string) (string, error) { return keychain.Get(n) }

func (kcStore) Set(n, v string) error { return keychain.Set(n, v) }

func login(args []string) error {
	if len(args) == 0 {
		return errors.New("использование: box login <секрет>   (например: echo $TOKEN | box login gitlab)")
	}
	name := args[0]
	// Without a config (it may be what is broken) the token is stored as is.
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "box: предупреждение:", err)
		cfg = &config.Config{}
	} else if len(servicesOfSecret(cfg, name)) == 0 {
		// A typo (gilab) would be saved without a word, and GitLab would stay without its token.
		var known []string
		for _, sec := range secretsOf(cfg) {
			known = append(known, sec.name)
		}
		msg := fmt.Sprintf("секрет %q не использует ни один сервис. Известные: %s\n  свой сервис заводится так: box service add %s --host …", name, strings.Join(known, ", "), name)
		if _, err := os.Stat(config.ProfilePath()); err != nil {
			msg += "\n  GitLab, Jira и другие сервисы компании ставит профиль: box setup"
		}
		return errors.New(msg)
	}
	var hint, pattern, tokenURL string
	for _, svc := range servicesOfSecret(cfg, name) {
		if svc.Auth != "" {
			d, err := auth.Get(svc.Auth)
			if err != nil {
				return err
			}
			msg, err := d.Login(kcStore{}, name, auth.Params{Command: svc.TokenCommand}, args[1:])
			if err != nil {
				return fmt.Errorf("%w\nиспользование: box login %s %s", err, name, d.Usage)
			}
			fmt.Fprintln(os.Stderr, "box:", msg)
			return nil
		}
		if hint == "" {
			hint = svc.LoginHint
		}
		if pattern == "" {
			pattern = svc.TokenPattern
		}
		if tokenURL == "" {
			tokenURL = svc.TokenURL
		}
	}
	if len(args) > 1 {
		return errors.New("использование: box login <секрет>   (например: echo $TOKEN | box login gitlab)")
	}
	if hint != "" {
		fmt.Fprintln(os.Stderr, "box:", hint)
	}
	if tokenURL != "" && isTerminal() {
		fmt.Fprintln(os.Stderr, "  создать токен:", tokenURL)
	}
	var raw string
	if isTerminal() {
		raw, err = readHidden(fmt.Sprintf("Токен для %s (ввод скрыт): ", name))
	} else {
		// A pipe may carry the whole output of an interactive tool
		// (`claude setup-token | box login claude`), not only the token.
		var data []byte
		data, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<16))
		raw = string(data)
	}
	if err != nil {
		return err
	}
	value, err := tokenFrom(pattern, raw)
	if err != nil {
		if hint != "" {
			err = fmt.Errorf("%w. %s", err, hint)
		}
		return err
	}
	if err := storeLogin(cfg, name, value, keychain.Set); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "box: %s сохранён в Keychain\n", name)
	return nil
}

// storeLogin checks a typed-in token and stores it with set.
func storeLogin(cfg *config.Config, name, value string, set func(name, value string) error) error {
	// A rotation running in another box would revoke the token being stored, or
	// store its own successor over it: wait for it, and keep it out until done.
	if rotated(cfg, name) {
		unlock, err := gitlab.LockRotation(stateDir())
		if err != nil {
			return err
		}
		defer unlock()
	}
	if err := checkGitLabLogin(cfg, name, value); err != nil {
		return err
	}
	if err := checkVerifiedLogin(cfg, name, value); err != nil {
		return err
	}
	if err := set(name, value); err != nil {
		return err
	}
	_ = os.Remove(stateDir() + "/rotated-" + name) // a new token starts a new rotation cycle
	return nil
}

// rotated reports whether box rotates the secret (rotate: gitlab-pat).
func rotated(cfg *config.Config, secret string) bool {
	return slices.ContainsFunc(servicesOfSecret(cfg, secret), func(s config.Service) bool { return s.Rotate == "gitlab-pat" })
}

// servicesOfSecret returns the services that use a Keychain secret, in name order.
func servicesOfSecret(cfg *config.Config, secret string) []config.Service {
	var out []config.Service
	for _, n := range slices.Sorted(maps.Keys(cfg.Services)) {
		if cfg.Services[n].Secret == secret {
			out = append(out, cfg.Services[n])
		}
	}
	return out
}

// readHidden asks for a secret in the terminal without echoing it.
func readHidden(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	setEcho(false)
	// Ctrl-C must not leave the terminal without echo.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
			setEcho(true)
			fmt.Fprintln(os.Stderr)
			os.Exit(130)
		case <-done:
		}
	}()
	defer func() { signal.Stop(sig); close(done); setEcho(true); fmt.Fprintln(os.Stderr) }()
	return readLine(os.Stdin) // one line: a terminal never sends EOF after Enter
}

// setEcho switches terminal echo. stty works on its stdin, so it must be the
// terminal: with the default (/dev/null) it fails silently and the token stays visible.
func setEcho(on bool) {
	arg := "-echo"
	if on {
		arg = "echo"
	}
	cmd := exec.Command("stty", arg)
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}

var ansiSeq = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// tokenFrom extracts the secret from what was typed or piped in. Terminal
// control sequences are dropped. With a pattern (services.<name>.token_pattern)
// the token is looked up by its shape, because `claude setup-token` prints a
// whole screen (escape codes, prompts) when its output is piped, and storing
// that would send garbage as the token. Otherwise it is the first non-empty line.
func tokenFrom(pattern, raw string) (string, error) {
	raw = ansiSeq.ReplaceAllString(raw, "")
	if pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return "", err
		}
		if t := re.FindString(raw); t != "" {
			return t, nil
		}
		return "", errors.New("в вводе нет токена нужного вида")
	}
	for _, line := range strings.Split(raw, "\n") {
		if v := strings.TrimSpace(line); v != "" {
			return v, nil
		}
	}
	return "", errors.New("пустой токен")
}

// readLine reads the first line. It must not wait for EOF: in a terminal the
// user presses Enter and nothing closes stdin, so reading to the end hangs.
// A pipe that ends without a newline (printf %s "$T" | box login x) works too.
func readLine(r io.Reader) (string, error) {
	line, err := bufio.NewReaderSize(io.LimitReader(r, 1<<16), 1<<16).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return line, nil
}
