# Установка и первая сессия

## Суть

За 15 минут: поставить `box`, завести токены, проверить защиту и попробовать три режима — спросить,
поработать вместе с агентом, отдать задачу целиком.

Права администратора не нужны: всё ставится в `~/.box`, `~/.microsandbox` и `~/.local/bin`.

## Быстро

```sh
git clone https://github.com/viartemev/box.git && cd box
./install.sh                 # ставит microsandbox, CoreDNS, box и запускает box setup
box doctor                   # проверяет, что защита работает

cd ~/Projects/service
box ask "как устроен модуль оплаты?"   # только ответ
box                                    # работать вместе с агентом
box task -d "почини флаки-тест TestOrders"   # в фоне: клон в VM, draft MR
```

## Что нужно

| | |
| --- | --- |
| **Mac** | macOS на Apple Silicon (microsandbox использует Hypervisor.framework) |
| **Go** | для сборки `box` из исходников: <https://go.dev/dl/> |
| **Docker с buildx** | для сборки образов агентов: `brew install docker-buildx`. Без buildx Docker предупреждает, что старый builder устарел |
| **Подписка LLM** | Claude Pro/Max (Claude Code и pi) или ChatGPT Plus/Pro (Codex) |
| **Токен GitLab** | личный PAT с правом `api`. Безопаснее — отдельная учётка `agent-<логин>` с ролью Reporter: см. [Токены GitLab](services.md#gitlab-личный-токен-или-учётка-агента) |

## 1. Установка

```sh
./install.sh
```

Что делает установщик:

- ставит microsandbox 0.7.14 и CoreDNS 1.15.0 (версии и sha256 закреплены в `internal/deps/deps.lock`, архивы берутся из релизов GitHub, без `curl | sh`);
- собирает `box` в `~/.box/bin` и кладёт ссылку в `~/.local/bin`;
- запускает `box setup` — настройку по шагам.

### Вариант: Homebrew

```sh
brew tap viartemev/box
brew trust viartemev/box   # brew просит это для любого стороннего tap
brew install box
box setup                  # один раз: профиль, агенты, токены, резолвер
box doctor
```

Формулу box генерирует скрипт из `internal/deps/deps.lock`, поэтому пины microsandbox и CoreDNS в
brew и в `install.sh` совпадают. Проверить формулу из своего дерева, без релиза и tap:
`bash scripts/brew-local.sh install` (и `uninstall`, чтобы убрать).

Чем отличается от `install.sh`:

| | `install.sh` | `brew-local.sh` |
| --- | --- | --- |
| бинарь | `~/.box/bin/box`, ссылка в `~/.local/bin` | префикс brew (`/opt/homebrew/bin/box`) |
| состояние, журнал | `~/.box` | `<prefix>/var/box` |
| обновление | `box upgrade` (git pull + пересборка) | `bash scripts/brew-local.sh install` снова |
| профиль, `box.yaml`, токены | общие: `~/.config/box` и Keychain | то же |
| microsandbox | `~/.microsandbox` | тот же (переиспользуется) |

Две установки рядом не мешают друг другу: `~/.local/bin` идёт в `PATH` раньше префикса brew. Но
`box setup` пишет в LaunchAgent резолвера абсолютные пути своей установки — не запускайте его из
brew-сборки, пока работаете из `install.sh`. Снять: `bash scripts/brew-local.sh uninstall`.

### `box setup`: три шага

1. **Кто вы** — профиль, то есть роль: `dev` (разработчик) или `analyst` (аналитик). От роли зависит, какие агенты и сервисы отмечены на следующем шаге, и агент по умолчанию. Профили вшиты в `box` (`catalog/`).
2. **С чем вы работаете** — агенты и сервисы компании. Отметить можно любой сервис, не только из роли. Невыбранного сервиса нет в конфиге совсем: его хост закрыт из VM, токен к нему не уходит.
3. **Входы и токены** — по очереди для выбранного. Для Claude Code `box` сам запускает `claude setup-token`, вход Codex забирает из `~/.codex/auth.json`. Для GitLab и Jira показывает, где создать токен, и проверяет его запросом к сервису. Enter — пропустить, потом `box login <имя>`.
   Если выбран pi, `box` предложит перенести провайдеров моделей из `~/.pi/agent/models.json` вместе с ключами и выбрать модель, с которой pi начинает (потом — `box pi model`). Если это модель провайдера, вход Claude для pi не спрашивается.

Перед входами `box` ставит корпоративный CA в `~/.config/box/corp-ca.pem` и DNS-резолвер для
песочниц (LaunchAgent `dev.box.dns`), а пока вы вводите токены, в фоне собирает образы выбранных
агентов, если Docker запущен.

`box setup` можно запускать снова в любой момент: добавить сервис, сменить агента, ввести токен.
Профиль задаётся заранее: `BOX_PROFILE=dev ./install.sh` или `box setup --profile analyst`; `none` —
без профиля, только публичные сервисы. При `box upgrade` вопросов нет: тот же профиль ставится заново
(`box setup --refresh`).

## 2. Проверка

```sh
box doctor
```

Проверяет microsandbox, резолвер, корпоративный CA, образы, токены и их сроки — только того, чем ты
пользуешься. Затем поднимает живую VM с фиктивным секретом и убеждается, что внутри только заглушка
и наружу не выйти. Если что-то красное — [Если что-то не так](troubleshooting.md).

## 3. Первый вопрос: `box ask`

Агент ничего не меняет: папка и сервисы только на чтение. Тикет Jira или MR прочитает, комментарий
не напишет.

```sh
cd ~/Projects/service
box ask "как устроен модуль оплаты?"
box ask "что просят в SHOP-42 и где это в коде?"
```

Откроется обычный интерфейс агента с твоим вопросом: шаги свёрнуты, можно спросить ещё.

Для чужого кода — `box --untrusted`: папка только на чтение, сеть только к LLM, токенов GitLab и
Jira в VM нет.

## 4. Работа вместе с агентом: `box`

```sh
box ~/Projects/service
```

Агент правит файлы, гоняет тесты, ходит в GitLab и Jira. `.git` смонтирован только на чтение:
коммитишь ты. После сессии `box` покажет файлы, которые потом выполнятся на хосте, и запросы,
которые заблокировала песочница.

```text
box: агент изменил в ~/Projects/service файлы, которые выполняются на хосте — проверьте их перед запуском:
  Makefile                                 сборка: выполнится при make/task/just
  scripts/gen.sh                           скрипт
```

**Проверь эти файлы, прежде чем запускать что-то на хосте.** Подробнее — [режимы работы](usage.md#отчёт-после-сессии).

## 5. Фоновая задача: `box task`

`box task` клонирует проект внутри VM, запускает агента, коммитит и открывает **draft MR** из форка.
С хоста ничего не монтируется.

```sh
cd ~/Projects/service && box task "почини флаки-тест TestOrders"
box task -d "обнови зависимости"                        # в фоне
box task -d --repo ecom/backend/other "обнови зависимости"   # другое репо
box ps                                                   # что идёт и что завершилось
box logs -f box-task-153012-a1b2                         # вывод задачи
box clean session <имя>                                  # убрать завершённую задачу и её лог
```

Первый `box task` в терминале спросит, куда пушить ветку, и запомнит выбор в `box.d/task.yaml`. Для запуска без терминала задай `task.fork_namespace` заранее.

Мерж всегда за человеком: читай MR перед мержем, а изменения в `.gitlab-ci.yml` — до запуска пайплайна.

## Входы вручную

Всё это делает `box setup`; здесь — то же самое отдельными командами. Токен хранится в Keychain:
`box` пишет его через Security.framework, поэтому без запроса пароля его читает только сам `box`.
Ввод скрыт, значение можно передать через stdin.

```sh
claude setup-token | box login claude   # подписка Claude: для Claude Code и pi
box login gitlab                        # PAT GitLab с правом api
box login jira                          # PAT Jira
```

Для Codex:

```sh
codex login && box login codex          # box импортирует ~/.codex/auth.json
rm ~/.codex/auth.json                   # не codex logout: он отзовёт токен
```

Refresh-токен Codex одноразовый: если обновлять его будут и Codex на хосте, и `box`, один из них
сломается. Поэтому файл на хосте удаляют.

> [!tip]
> Вход в LLM можно пропустить. Если у агента по умолчанию (`claude`) нет входа, первый `box`
> предложит агента, чей вход найден на этом Mac, и сразу запустит `box login`.

**Личный токен GitLab** агент использует с твоими правами: в песочнице только заглушка, но запросы
идут от твоего имени. Безопаснее отдельная учётка `agent-<логин>` с ролью Reporter и ротацией
токена — см. [Токены GitLab](services.md#gitlab-личный-токен-или-учётка-агента).

## Что дальше

- [Другой агент или свой из npm](agents.md)
- [Свой сервис с токеном: Sonar, Sentry, внутренний API](services.md)
- [CLI-инструменты в VM](tools.md)
- [Docker и Go в песочнице](usage.md#docker)
- [Как всё устроено](architecture.md) и [что защищено](security.md)

## Обновление

```sh
box upgrade                 # git fetch, перемотка ветки клона, ./install.sh без вопросов
box doctor
```

`install.sh` пересоберёт `box` и те собранные образы, что устарели (если запущен Docker); выбор из
`box setup` остаётся. `cd box && git pull && ./install.sh` тоже обновит, но заново пройдёт `box setup`
по шагам. Устаревший образ `box` замечает сам (при сборке запоминает хэш исходников): сессия с ним
начинается с предупреждения, `box doctor` показывает ошибку, `box images build` без аргументов
пересобирает только устаревшие.

Чтобы обновить версию агента (Claude Code, Codex, pi), поменяй `ARG` в `images/<агент>/Dockerfile` и
выполни `./install.sh`: исходники образов вшиты в `box`, и `box images build` без переустановки собрал
бы прежнюю версию.

## Удаление

```sh
box clean --running                                            # песочницы сессий
box clean state --all                                          # история агентов и образы Docker проектов
for s in gitlab jira claude codex; do box logout "$s"; done    # токены из Keychain, пока box ещё есть
launchctl bootout gui/$(id -u)/dev.box.dns                     # DNS-резолвер
rm -f ~/Library/LaunchAgents/dev.box.dns.plist
launchctl bootout gui/$(id -u)/dev.box.machine-policy               # прокси правил машин, если был
rm -f ~/Library/LaunchAgents/dev.box.machine-policy.plist
rm -rf ~/.box ~/.config/box ~/.local/bin/box
```

Токены своих сервисов (`box service list`) удаляются так же, через `box logout <имя>`.
microsandbox лежит отдельно в `~/.microsandbox` и `~/.local/bin/msb`: удали их, если он больше не нужен.
