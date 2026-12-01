# Как выложить box на GitHub

## Состояние

Опубликовано (2026-12-01):

| | |
| --- | --- |
| Репозиторий | <https://github.com/viartemev/box> — публичный, история из одного коммита «initial public release» |
| CI | `.github/workflows/ci.yml` зелёный на `ubuntu-latest` и `macos-latest` |
| Релиз | <https://github.com/viartemev/box/releases/tag/v0.1.0> — три платформы и `sha256sums.txt` |
| Tap | <https://github.com/viartemev/homebrew-box>, `Formula/box.rb` из `scripts/formula.sh` |
| Установка | `brew tap viartemev/box && brew trust viartemev/box && brew install box` |

Что выяснилось по дороге и учтено в файлах:

- **Homebrew 7 не ставит из непроверенного tap**: `brew trust viartemev/box` — отдельный шаг, он есть в README;
- в `macos-latest` bash 3.2 и нет `jq`, а тесты `box-task` требуют bash 4.4+ — CI ставит их через brew;
- `gofmt` в CI смотрел на удалённый `profiles/` — поправлено на `catalog/`;
- имена внутренних хостов убраны из тестов, документации и `dns/Corefile` (отдельный MR в GitLab), поэтому публичный репозиторий не раскрывает топологию сети.

Чек-лист публикации: что уже готово, что нельзя выкладывать без решения, как выпустить релиз и
формулу Homebrew. Внутренние шаги компании — в конце.

## Что готово в репозитории

| Что | Файл |
| --- | --- |
| Лицензия MIT | `LICENSE` |
| README на английском, русский рядом | `README.md`, `README.ru.md` |
| Политика безопасности и правила участия на английском | `SECURITY.md`, `CONTRIBUTING.md` (+ `.ru.md`) |
| CI: сборка, тесты, каталог, shellcheck | `.github/workflows/ci.yml` |
| Релиз по тегу: три платформы, sha256, GitHub Release | `.github/workflows/release.yml` |
| Формула Homebrew из `internal/deps/deps.lock` | `scripts/formula.sh` |
| Каталог компании вместо форка | `box catalog source|update|none|--check`, `docs/catalog.md` |
| Состояние box вне Cellar для brew | `BOX_HOME` в `internal/dns` (формула ставит его в `var/box`) |

## Стоп-факторы: без них не публиковать

1. **Права на код.** box написан на работе, значит права, скорее всего, у работодателя. Нужно
   письменное решение юристов и ИБ — до создания публичного репозитория, а не после. Пока его нет,
   репозиторий приватный.
2. **История git.** 347 коммитов; в тестах, комментариях и `internal/config/default.yaml`
   встречаются `example.corp`, `jira.example.corp`, `sonar.example.corp`. Секретов там нет, но это
   карта внутренней сети. Три варианта:
   - **рекомендую** — опубликовать одним коммитом: `git checkout --orphan public && git commit -m "initial public release"`,
     дальше история чистая и публичная;
   - отскрабить историю: `git filter-repo --replace-text expressions.txt` (дольше, ломает все хеши);
   - принять как есть — только если ИБ разрешила раскрыть имена хостов.
3. **Проверка на секреты.** `gitleaks detect --no-git` по рабочему дереву и по тому, что попадает в
   публичный коммит. Токенов в коде нет, но проверка обязательна и её результат прикладывается к
   решению.
4. **Владелец лицензии.** В `LICENSE` стоит `Viacheslav Artemiev`. Если права у работодателя — там
   должно быть его имя.

## Шаги публикации

```sh
# 1. пустой репозиторий на GitHub, затем remote
git remote add github git@github.com:viartemev/box.git

# 2. публикация (вариант «один коммит»)
git checkout --orphan public
git commit -m "initial public release"
git push github public:main
```

3. Включить Actions в настройках репозитория. Первый прогон `ci.yml` — на `ubuntu-latest` и
   `macos-14`; macOS-раннер бесплатен для публичных репозиториев.
4. Тег: `git tag -a v0.1.0 -m "box 0.1.0" && git push github v0.1.0` → `release.yml` соберёт
   `box_v0.1.0_{darwin_arm64,linux_amd64,linux_arm64}.tar.gz`, sha256 и GitHub Release.
5. Формула Homebrew: создать репозиторий `homebrew-box`, в нём `Formula/`. Дальше один из двух путей:
   - **автоматически:** в `box` добавить `vars.TAP_REPO=viartemev/homebrew-box` и
     `secrets.TAP_TOKEN` (PAT с правом push) — `release.yml` обновит формулу сам;
   - **руками:** `scripts/formula.sh <версия> <sha256 архива исходников> > Formula/box.rb` и коммит.
6. Проверить на чистой машине:

```sh
brew tap viartemev/box && brew install box
box setup && box doctor
```

## Дальше, когда публичное

- Bottle: `brew bottle` на `macos-14` в CI — установка без Go и без сборки (~1 мин сейчас).
- Перевод `docs/` на английский: сейчас по-русски, английский только README.
- Паритет CI: `.gitlab-ci.yml` (корпоративный) и `.github/workflows/ci.yml` (публичный) должны
  проверять одно и то же — сейчас да, но это надо держать в голове при правках обоих.

## Каталог компании (не публиковать)

Сервисы компании вынесены из репозитория в отдельный каталог — `~/Projects/box-catalog`
(один коммит): `company.yaml` (корпоративный CA и DNS), `services/` (gitlab, jira, confluence,
grafana), `roles/` (dev, analyst).

```sh
# приватный репозиторий в GitLab компании, затем на каждой машине:
box catalog source git@gitlab.example.corp:infra/box-catalog.git
box catalog update    # обновление
box profile           # каталог: <URL>@<коммит>
```

CI каталога — `box catalog --check` (см. `docs/catalog.md`): каталог, который ломает `box setup`,
не должен попасть никому.

## Локальная проверка формулы

Формулу можно поставить brew без тега и без публикации tap:

```sh
bash scripts/brew-local.sh install     # архив из рабочего дерева → формула → временный tap → brew
bash scripts/brew-local.sh uninstall   # снять и убрать tap и var/box
```

Ставится в префикс brew (`/opt/homebrew/Cellar` + обёртка `bin/box`, состояние — `var/box`), рабочая
установка из `install.sh` (~/.box) остаётся нетронутой: в PATH `~/.local/bin` идёт раньше. Профиль и
токены общие (`~/.config/box`, Keychain), сессии и состояние — разные.

**С brew-сборкой не запускать `box setup`, пока стоит рабочая:** он перепишет LaunchAgent резолвера
на `<prefix>/var/box/bin/coredns`, и после `brew uninstall` резолвер останется без бинарника.

## Что проверено на этой машине

Прогон 2026-12-01, macOS Apple Silicon, Go 1.26.

| Проверка | Результат |
| --- | --- |
| `gofmt`, `go vet ./...` | чисто |
| `go test ./...` и `go test -race ./...` | все пакеты ok |
| Кросс-сборка `darwin_arm64`, `linux_amd64`, `linux_arm64` теми же флагами, что в `release.yml` | три бинаря, 10–11 МБ, `box version` печатает тег из `-X main.version` |
| `box catalog --check catalog` | 2 сервиса, 2 роли |
| Overlay: свой сервис и роль поверх встроенных | `--check` видит 2 сервиса и 3 роли |
| `box catalog source` / `update` / `none`, повторный `source`, `update` без каталога, битый каталог | все шесть сценариев ведут себя как задумано |
| Homebrew: `brew install --build-from-source` локальной формулы | ставится, `box version` → `0.1.0`, обёртка в `bin/box` с `BOX_HOME` |
| Homebrew: `brew reinstall` (апгрейд версии) | падало на `EEXIST` у `var/box/bin/coredns` — исправлено в `scripts/formula.sh` |
| Homebrew: `scripts/brew-local.sh install` / `uninstall` | ставится и снимается из рабочего дерева; `box version` говорит «установка из пакета», а не «клон неизвестен» |
| `box doctor` на brew-установке | поймал два настоящих дефекта: `msb` искали не там, и microsandbox отказывается работать из `/opt/homebrew/Cellar` (`catalog ancestor … permits path substitution`) |
| `gitleaks detect --no-git` | 9 срабатываний `generic-api-key`, все — фикстуры в `*_test.go`; добавлен `.gitleaks.toml` с allowlist по тестам, повторный прогон чист |
| `yamllint` по `catalog/` и `.github/` | чисто (правило `line-length` выключено в `.yamllint.yaml`) |

Дефект с microsandbox закрыт кодом: `sandbox.EnsureMsb` копирует `msb` и `libkrunfw` из `libexec` в
`~/.microsandbox` (0700) на шаге `box setup`, потому что microsandbox не запускается из префикса,
куда может писать кто-то ещё. Покрыто юнит-тестом `internal/sandbox/msbinstall_test.go`.

## Что осталось непроверенным

- `brew install` из настоящего репозитория `homebrew-box` по тегу: нужен тег и публичный tap.
- Запуск `GitHub Actions` (`ci.yml`, `release.yml`) — синтаксис проверен, workflow не исполнялись.
- `shellcheck` и `actionlint` на этой машине не стоят — строки CI проверят их впервые.
- Копирование `msb` через `box setup` на реальной brew-установке: проверено юнит-тестом, не живьём
  (живой прогон поставил бы LaunchAgent и образы).
- Bottle нет: brew-установка собирает box из исходников и требует Go.
