package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"box/internal/config"
)

const profileUsage = `box profile — какой профиль стоит: роль, её сервисы и хосты

Профиль — это роль (разработчик, аналитик): какие агенты и сервисы компании нужны для работы.
Роли и сервисы берутся из каталога: встроенный — catalog/ в репозитории box, каталог компании —
~/.config/box/catalog поверх него (box catalog source <URL>).

  box profile                  какой профиль стоит и какие есть
  box setup                    выбрать или сменить профиль, отметить агентов и сервисы, ввести токены
  box setup --profile <роль>   то же без вопроса о роли

Профиль записывается в ~/.config/box/box.d/00-profile.yaml и накладывается на встроенный
конфиг, а ~/.config/box/box.yaml — поверх профиля: там можно поменять любое его поле.
`

func profileCommand(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("box profile без аргументов: %q (сменить профиль — box setup --profile <роль>)", args[0])
	}
	return profileShow(os.Stdout)
}

// installedProfile is what box setup wrote: the role and the chosen services.
type installedProfile struct {
	role, installed string
	services        []string
}

// installProfile writes the profile of a role with the chosen services (nil —
// the role's own). The whole config is checked with it first: a broken profile
// would stop every box command.
func installProfile(c *catalog, r *role, chosen []string, now time.Time) (*config.Config, installedProfile, error) {
	data, err := c.profile(r, chosen)
	if err != nil {
		return nil, installedProfile{}, err
	}
	if chosen == nil {
		chosen = r.services
	}
	out := fmt.Appendf(nil, `# Профиль box. Записан командой box setup: не правьте, она перезапишет файл.
# Свои значения — в ~/.config/box/box.yaml, он накладывается поверх профиля.
# profile: %s
# services: %s
# installed: %s

`, r.name, strings.Join(chosen, ","), now.UTC().Format(time.RFC3339))
	out = append(out, data...)
	cfg, err := updateConfigFile(config.ProfilePath(), func([]byte) ([]byte, error) { return out, nil })
	if err != nil {
		return nil, installedProfile{}, fmt.Errorf("профиль %s не поставлен: %w", r.name, err)
	}
	p, err := parseProfile(out)
	return cfg, p, err
}

// parseProfile reads the header written by installProfile.
func parseProfile(data []byte) (installedProfile, error) {
	var p installedProfile
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "#") {
			break // the header ends with an empty line
		}
		if v, ok := strings.CutPrefix(line, "# profile: "); ok {
			p.role = v
		}
		if v, ok := strings.CutPrefix(line, "# services: "); ok {
			p.services = splitList(v)
		}
		if v, ok := strings.CutPrefix(line, "# installed: "); ok {
			p.installed = v
		}
	}
	if p.role == "" {
		return p, fmt.Errorf("%s записан не box setup: выберите профиль заново (box setup)", config.ProfilePath())
	}
	return p, nil
}

func profileShow(w io.Writer) error {
	c, err := activeCatalog()
	if err != nil {
		return err
	}
	available := func() {
		fmt.Fprintln(w, "профили:")
		for _, r := range c.roles {
			fmt.Fprintf(w, "  %-10s %s — %s\n", r.name, r.title, r.description)
		}
		fmt.Fprintf(w, "каталог:   %s\n", catalogOrigin())
		fmt.Fprintln(w, "выбрать или сменить: box setup")
	}
	data, err := os.ReadFile(config.ProfilePath())
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(w, "профиль не выбран: в конфиге только публичные сервисы (LLM, модули Go, Docker Hub)")
		available()
		return nil
	}
	if err != nil {
		return err
	}
	p, err := parseProfile(data)
	if err != nil {
		return err
	}
	title := p.role
	if r, err := c.role(p.role); err == nil {
		title = r.title + " (" + r.name + ")"
	}
	fmt.Fprintf(w, "профиль:   %s\n", title)
	fmt.Fprintf(w, "поставлен: %s\n", p.installed)
	fmt.Fprintf(w, "файл:      %s\n", config.ProfilePath())
	// Hosts as the whole config has them: box.yaml may change a profile field.
	cfg, err := config.Load()
	if err == nil {
		fmt.Fprintf(w, "агент:     %s\n", cfg.DefaultAgent)
	}
	for _, name := range p.services {
		host := "?"
		if err == nil {
			host = cfg.Services[name].Host
		}
		fmt.Fprintf(w, "  %s → %s\n", name, host)
	}
	available()
	return err
}
