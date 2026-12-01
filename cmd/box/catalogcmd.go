package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"text/tabwriter"
	"time"

	"box/internal/config"
)

const catalogUsage = `box catalog — что можно подключить: сервисы компании и CLI-инструменты

  box catalog                   всё, что есть, и что уже подключено
  box add <имя>                 подключить: сервис (хост и токен в профиль) или инструмент (скачать в ~/.box/tools)
  box rm <имя>                  убрать

  box catalog source <URL>      каталог компании поверх встроенного: services/, roles/, company.yaml
  box catalog update            обновить каталог компании из его репозитория
  box catalog none              вернуться к встроенному каталогу
  box catalog --check <папка>   проверить каталог, ничего не ставя (гейт в его CI)

Встроенный каталог — catalog/ в репозитории box: публичные GitLab, GitHub, Jira, Confluence.
Каталог компании лежит в ~/.config/box/catalog и перекрывает файлы встроенного с теми же
именами: так Магнит и любая другая компания заводит свои сервисы и роли без форка box.
Как написать свой — docs/catalog.md. Идущие сессии изменений не видят.
`

// catalogItem is one line of box catalog: a service of the profile catalog or a tool.
type catalogItem struct {
	name, kind, description string
	on                      bool   // the service is in the profile, the tool is installed
	note                    string // what is left to do: a token, an update
}

const (
	kindService = "сервис"
	kindTool    = "инструмент"
)

func catalogItems(cat *catalog, cfg *config.Config, p installedProfile, hasProfile bool) []catalogItem {
	var out []catalogItem
	for _, s := range cat.services {
		it := catalogItem{name: s.name, kind: kindService, description: s.svc.Description}
		if hasProfile && slices.Contains(p.services, s.name) {
			it.on = true
			if ok, err := hasToken(s.svc); err == nil && !ok {
				it.note = "нет токена: box login " + s.svc.Secret
			}
		}
		out = append(out, it)
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Tools)) {
		t := cfg.Tools[name]
		it := catalogItem{name: name, kind: kindTool, description: t.Description}
		if _, err := os.Stat(filepath.Join(toolsBin(), name)); err == nil {
			it.on = true
		}
		out = append(out, it)
	}
	return out
}

func catalogShow() error {
	cat, err := activeCatalog()
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	p, hasProfile := installedProfileInfo()
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ИМЯ\tТИП\tСОСТОЯНИЕ\tОПИСАНИЕ")
	for _, it := range catalogItems(cat, cfg, p, hasProfile) {
		state := "—"
		if it.on {
			state = "подключён"
			if it.kind == kindTool {
				state = "установлен"
			}
			if it.note != "" {
				state += " (" + it.note + ")"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", it.name, it.kind, state, it.description)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Printf("\nкаталог: %s\n", catalogOrigin())
	if !hasProfile {
		fmt.Println("\nпрофиль не выбран: сервисы подключаются после box setup")
	}
	return nil
}

func addCommand(args []string) error { return catalogChange(args, true) }
func rmCommand(args []string) error  { return catalogChange(args, false) }

// catalogChange adds or removes one catalog entry. A service is a change of the
// installed profile (the same as unmarking it in box setup); a tool is box tools add|rm.
func catalogChange(args []string, add bool) error {
	verb := map[bool]string{true: "add", false: "rm"}[add]
	if len(args) != 1 {
		return fmt.Errorf("использование: box %s <имя> (список: box catalog)", verb)
	}
	name := args[0]
	cat, err := activeCatalog()
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	isService := slices.Contains(cat.names(), name)
	_, isTool := cfg.Tools[name]
	switch {
	case isService && isTool:
		return fmt.Errorf("%q есть и сервисом, и инструментом: box service … или box tools add|rm %s", name, name)
	case isTool:
		if add {
			return toolsAdd([]string{name})
		}
		return toolsRemove(name)
	case !isService:
		return fmt.Errorf("в каталоге нет %q (список: box catalog; свой инструмент: box tools add, свой сервис: box service add)", name)
	}
	p, ok := installedProfileInfo()
	if !ok {
		return errors.New("профиль не выбран: сначала box setup")
	}
	r, err := cat.role(p.role)
	if err != nil {
		return err
	}
	chosen := slices.DeleteFunc(slices.Clone(p.services), func(s string) bool { return !slices.Contains(cat.names(), s) })
	switch has := slices.Contains(chosen, name); {
	case add && has:
		fmt.Printf("box: сервис %s уже подключён\n", name)
		return nil
	case add:
		chosen = append(chosen, name)
	case !has:
		fmt.Printf("box: сервиса %s нет в профиле\n", name)
		return nil
	default:
		chosen = slices.DeleteFunc(chosen, func(s string) bool { return s == name })
	}
	if _, _, err := installProfile(cat, r, chosen, time.Now()); err != nil {
		return err
	}
	if !add {
		fmt.Printf("box: сервис %s убран из профиля; токен в связке ключей остался (box logout)\n", name)
		return nil
	}
	fmt.Printf("box: сервис %s подключён\n", name)
	for _, s := range cat.services {
		if s.name == name {
			if ok, err := hasToken(s.svc); err == nil && !ok {
				fmt.Printf("box: токен: box login %s\n", s.svc.Secret)
			}
		}
	}
	return nil
}
