# Конфигурация

## Суть

Конфиг собирается из четырёх слоёв: встроенный `default.yaml` → профиль (`box setup`) → твой
`~/.config/box/box.yaml` → файлы `~/.config/box/box.d/*.yaml`, которые пишут команды `box`. Сервисы и
агенты сливаются **по полям**: задаёшь только то, что меняется.

Два правила, из которых всё следует:

- **Конфиг читается только с хоста.** Из репозитория — никогда: в режиме `box` агент пишет в папку и
  добавил бы себе хост в allowlist.
- **Конфиг проверяется при каждой загрузке.** Неизвестное поле (опечатка вроде `header:` вместо
  `headers:`) — ошибка, а не молчание: в сообщении будут файл, путь к полю и строка.

## Быстро

```sh
box --dry-run        # что получит агент в этой папке: итог всех слоёв, без запуска
box profile          # какой профиль стоит
box project          # настройки проекта для этой папки
```

Свой конфиг — `~/.config/box/box.yaml`:

```yaml
task:
  fork_namespace: infra/agents  # форки для box task; обычно спрашивает первый box task в терминале
resources:
  cpus: 6
  memory: 8G
services:
  gitlab:
    agent_user: bot-ivanov             # если учётка агента называется не agent-*
  sonar:                               # новый внутренний сервис (проще: box service add)
    host: sonar.example.corp
    dns: corp
    secret: sonar
    env: SONAR_TOKEN
    headers: [Authorization]           # обязательно: без списка токен утечёт через эхо
    description: "SonarQube: качество кода и issues"   # это видит агент
    modes: [box, task]
```

Изменения видят только новые сессии. DNS-резолвер `box` обновит сам перед следующей сессией (CoreDNS
перечитывает Corefile, у идущих сессий DNS не пропадает).

## Где лежит конфиг

| Файл | Кто пишет | Что в нём |
| --- | --- | --- |
| [`internal/config/default.yaml`](../internal/config/default.yaml) | вшит в бинарник | все значения по умолчанию, с комментариями |
| `~/.config/box/box.yaml` | ты | свои значения в том же формате |
| `~/.config/box/box.d/*.yaml` | команды `box` | `00-profile.yaml` (профиль), `services.yaml` (`box service`), `agents.yaml` (`box agents`), `tools.yaml` (`box tools`), `mcp.yaml` (`box mcp`), `pi-providers.yaml` (`box pi import`), `task.yaml` (куда `box task` пушит ветку) |

Порядок: `default.yaml` → профиль (`box.d/00-profile.yaml`) → `box.yaml` → остальные `box.d/*.yaml` и
`box.d/*.yml` по имени. Списки (`headers`, `modes` сервиса) заменяются целиком. Режимы встроены:
раздел `modes:` в `box.yaml`, `box.d` или профиле — ошибка, сервис включают в режим его полем
`services.<имя>.modes`.

Проверяются: формат хостов, переменных и заголовков, ссылки агентов на сервисы, ресурсы, имена
(сервисов и агентов — `a-z`, цифры и `-`; инструментов и MCP — ещё `_`; секретов — латиница, цифры,
`_` и `-`), образы `agents.<имя>.image` и `machine.image` (не с `-`), `task.fork_namespace`.

**Профиль** — это роль (`dev` — разработчик, `analyst` — аналитик): `box setup` спрашивает «Кто вы?»
и записывает в `00-profile.yaml` общую часть компании (корпоративный DNS), `config` роли и выбранные
сервисы компании. Невыбранного сервиса в конфиге нет совсем. Профили вшиты в `box` (`catalog/`);
файл перезаписывается при каждом `box setup`, поэтому свои значения — в `box.yaml`. Что стоит —
`box profile`, формат — в [справке CLI](cli.md#box-profile).

## services

Хосты, к которым песочница может ходить. Списки allowlist и DNS генерируются отсюда.

| Поле | Смысл |
| --- | --- |
| `host` | имя хоста без схемы и пути |
| `also` | ещё хосты того же сервиса (CDN, хост загрузок): тот же порт и DNS, токен на них не подставляется. Только имена, без масок |
| `kind` | `gitlab` — на этот хост настроены git (credential helper) и `glab` в VM; `jira` — отсюда `box task --jira` берёт задачу. Каждый — только у одного сервиса |
| `port` | TCP-порт; по умолчанию 443. Токен подставляется только на 443 |
| `dns` | `corp` — через корпоративный DNS, `public` — через публичный |
| `secret` | имя записи в Keychain (`box login <secret>`). Без него — хост без токена |
| `env` | переменная в VM, в ней заглушка `$MSB_<env>` |
| `headers` | **единственные** заголовки, куда подставляется токен. Обязателен при `secret` |
| `scheme` | слово перед токеном в примере для агента; на подстановку не влияет |
| `description` | что это за сервис; **видит агент** |
| `modes` | режимы, где сервис доступен: `box`, `task`, `machine` (`ask` получает сервисы `box` только на чтение; `untrusted` по умолчанию без сервисов) |
| `upstream_ca` | CA для проверки сертификата хоста (корпоративный); путь на хосте |
| `rotate` | `gitlab-pat` — ежедневный перевыпуск токена |
| `token_command` | команда на Mac, которая выдаёт короткоживущий токен при старте сессии (`auth: command`): список слов, без shell |
| `user` | логин для Basic: в VM лежит в `<переменная>_USER`, пароль — заглушкой |
| `agent_user` | точное имя учётки агента в GitLab; пусто — любая `agent-*` |
| `git` | `true` — git в VM авторизуется на этом хосте (второй GitLab, GitHub, Gitea): credential helper и `~/.netrc` отдают заглушку, SSH-адреса переписываются на HTTPS. Нужны `secret`, `env` и `Authorization` в `headers`. У `kind: gitlab` включено всегда |
| `git_user` | логин, с которым git шлёт токен (Basic): `oauth2` (по умолчанию, GitLab), `x-access-token` (GitHub) |
| `go_private` | шаблоны `GOPRIVATE` для модулей git-хоста (`[github.com/acme/*]`); по умолчанию весь хост, у публичных площадок (`github.com`, `gitlab.com`, `bitbucket.org`, `codeberg.org`) — ничего |
| `allow`, `deny` | правила по методу и пути, `"GET *"`, `"POST,PUT /api/v4/user/*"`: `allow` — всё, что можно (если задан), `deny` сильнее. Проверяет прокси `box` на хосте, только порт 443, см. [правила по методу и пути](policy-proxy.md) |
| `auth` | драйвер схемы входа, которую конфигом не описать: `chatgpt-oauth`, `command` |
| `strip_prefix` | отрезать от секрета перед передачей в `msb` (pi: `sk-ant-oat01-`) |
| `expose` | доп. переменные в VM; `{placeholder}` заменяется заглушкой |
| `token_pattern` | регулярка, по которой `box login` находит токен во вводе: так можно передать весь вывод `claude setup-token` |
| `login_hint` | подсказка в `box login` и `box setup`: откуда взять токен |
| `token_url` | страница, где создают токен: `box login` показывает её рядом с подсказкой |
| `verify` | путь GET-запроса, который с верным токеном отвечает 200, например `/rest/api/2/myself`. `box login` и `box setup` пробуют токен до сохранения: неверный не сохраняется, недоступный сервис — только предупреждение |
| `login_command` | команда на этой машине, которую `box setup` запускает для входа: токен ищется в её выводе по `token_pattern` (`claude setup-token`) или вход забирает схема `auth` (`codex login`) |

Встроенные: `anthropic`, `chatgpt`, `anthropic-pi` (LLM), `goproxy`, `gosumdb`, `npm`, `pypi`,
`pypi-files`, `dockerhub`; выключенные (`box service enable`): `crates`, `maven-central`,
`github-releases`. `gitlab`, `jira`, `confluence` и `grafana` приходят с профилем; профиль `dev` ещё
включает `pypi`, `pypi-files` и `npm` в режиме `box`, `analyst` — `pypi` и `pypi-files`.

**Эхо-сервисы** (httpbin, pastebin, webhook.site и подобные) в `services` не добавлять: они
возвращают агенту то, что он отправил, вместе с подставленным токеном. Известные отклоняются при загрузке.

## agents

| Поле | Смысл |
| --- | --- |
| `description` | что за агент и какая подписка нужна; показывается в `box agents` и при выборе |
| `image` | имя образа в microsandbox. Имя без домена (`box-claude:latest`) никогда не скачивается из реестра |
| `build` | откуда собрать образ: папка встроенных образов (`claude`) или папка хоста с `Dockerfile` `FROM box-base` |
| `command` | команда интерактивной сессии, без shell |
| `task_command` | команда для `box task` и `box ask`; `{prompt}` — текст задачи или вопрос. Без `{prompt}` агент на вопрос не ответит |
| `llm` | сервис LLM агента |
| `providers` | доп. LLM-сервисы только этого агента (провайдеры pi); доступны во всех режимах, секреты необязательны |
| `instructions` | файлы инструкций в VM (`~/…`): туда хук дописывает сервисы и инструменты |
| `files` | файлы конфигурации в VM: `путь в VM` → `{from: файл в ~/.config/box, check: pi-models}`. Настоящих секретов в них быть не может: `box` проверяет перед стартом |
| `state` | папки агента в VM (`~/…`), которые переживают сессию (история для `--resume`): том msb `box-state-<агент>-<хэш папки>`, только в режимах с папкой, см. [`box state`](cli.md#box-state) |
| `env` | обычные переменные агента в VM, см. ниже |
| `mcp_config` | формат конфига MCP агента, куда хук образа пишет серверы из `mcp`: `claude-json`, `codex-toml`, `pi-json` или `none` |

`default_agent` — агент по умолчанию (`claude`). Меняется командой `box agents default <имя>`: выбор
записывается в `~/.config/box/box.d/agents.yaml` и перекрывает `default_agent` из `box.yaml`.
`box agents` показывает, из какого файла взят агент по умолчанию.

**Переменные агента** — `agents.<имя>.env: {KEY: value}`, например `ANTHROPIC_BASE_URL` или
`ANTHROPIC_MODEL` у `claude`. Попадают в VM как есть, только в сессии этого агента; в машину —
переменные всех агентов из `machine.agents`. Секретов здесь нет: для них сервисы. Переменные `box`
(`PATH`, `BOX_*`, `MSB_*`…) и переменные сервисов (`env`, `expose`) заняты.

## Режимы

Режимы встроены в `box` (`modes` в `default.yaml`), менять их нельзя. Сервис попадает в режим своим
полем `services.<имя>.modes`; к сервисам режима добавляются LLM и `providers` агента. Для одной папки
сервисы добавляют [настройки проекта](cli.md#box-project).

| Свойство | Смысл |
| --- | --- |
| `mount` | `ro` — папка только на чтение; `rw` — с записью, `.git` всегда только на чтение; `none` — ничего с хоста |
| `on_violation` | заглушка не на свой хост: `block-and-terminate`, `block-and-log` или `block` |
| `read_only` | `true` — к сервисам, кроме LLM агентов, проходят только GET, HEAD и git fetch по HTTPS: их пропускает прокси правил `box` на хосте. Сервисы не на порту 443 в сессию не попадают, MCP-серверы не подключаются. В VM — `BOX_READ_ONLY=1` |

| Режим | Команда | `mount` | `services` | `on_violation` |
| --- | --- | --- | --- | --- |
| `ask` | `box ask` | `ro` | как у `box`, кроме реестров пакетов (`services_from: box`), `read_only: true` | `block-and-log` |
| `untrusted` | `box --untrusted` | `ro` | — | `block-and-terminate` |
| `box` | `box` | `rw` | `goproxy`, `gosumdb` + `gitlab`, `jira` профиля | `block-and-log` |
| `task` | `box task` | `none` | `goproxy`, `gosumdb` + `gitlab`, `jira` профиля | `block-and-terminate` |
| `machine` | `box machine` | `none` | `npm` + `gitlab`, `jira` профиля + LLM всех агентов образа | `block-and-log` |

С `rw` — `.git` только на чтение и отчёт после сессии.

## dns

```yaml
dns:
  listen: 127.0.0.1:5353
  corp: [10.0.0.53]
  public: [1.1.1.1, 77.88.8.8, 8.8.8.8]
```

Апстримы — строка или список IP-адресов, можно с портом (`10.0.0.53:53`, `[::1]:53`). `listen` — только
loopback с портом: резолвер отвечает песочницам, а не всей сети. Одно имя хоста — только в одной
группе: сервисы с одним хостом и разными `dns` не загрузятся. CoreDNS берёт первый живой апстрим и
пропускает упавшие. Публичные по умолчанию — не адрес роутера: LAN-адрес есть не везде, а LaunchAgent
без доступа к «Локальной сети» до него не достучится. После изменения — `box setup` (или просто
следующая сессия).

## go

```yaml
go:
  proxy: https://proxy.golang.org   # GOPROXY: один https-адрес, без ,direct
  sumdb: sum.golang.org             # GOSUMDB: "off", имя или "имя+ключ url"
  cache_volumes: 2                  # сколько сессий одновременно получают тёплый кеш; 0 — без кеша
```

Go доступен в тех режимах, где среди сервисов есть хост `go.proxy` (по умолчанию `box` и `task`); в
остальных `GOPROXY=off`. Модули с git-хостов (`kind: gitlab` и `git: true`) идут мимо прокси
(`GOPRIVATE`).

**Корпоративный прокси вместо публичного** закрывает канал наружу через `proxy.golang.org`:

```yaml
go:
  proxy: https://nexus.example.corp/repository/go/
  sumdb: "off"                                   # или sumdb через тот же прокси
services:
  goproxy: {host: nexus.example.corp, dns: corp}
```

Хосты `go.proxy` и `go.sumdb` должны быть в `services`, иначе конфиг не загрузится. Логин, пароль и
параметры, похожие на токен, в этих адресах не принимаются: в VM `GOPROXY` и `GOSUMDB` видны как есть.

## toolchains

npm и pip настраиваются так же, как Go: реестр — это сервис, а кеш — том microsandbox.

```yaml
toolchains:
  npm:
    services: [npm]                                  # без них менеджер работает офлайн
    env: {NPM_CONFIG_REGISTRY: https://registry.npmjs.org/}
    off_env: {NPM_CONFIG_OFFLINE: "true"}
    cache: /home/agent/.npm
    cache_volumes: 2
  pip:
    services: [pypi, pypi-files]
    env: {PIP_INDEX_URL: https://pypi.org/simple}
    off_env: {PIP_NO_INDEX: "1"}
    cache: /home/agent/.cache/pip
```

Реестры заведены сервисами `npm`, `pypi` и `pypi-files`, но в `box` и `task` по умолчанию не
включены: публичный реестр — канал наружу, а скрипты установки пакетов (`postinstall`, `setup.py`) —
чужой код в VM с токенами режима. Включить — режимы у сервисов: `services: {npm: {modes: [box, task]}}`,
для pip — у `pypi` и `pypi-files`. Toolchain включён там, где есть все его сервисы.

Где реестра нет, менеджер работает офлайн (`NPM_CONFIG_OFFLINE`, `PIP_NO_INDEX`) и берёт пакеты только
из кеша. Кеш (`~/.npm`, `~/.cache/pip`) живёт между сессиями в томах `box-npm-cache-<N>` и
`box-pip-cache-<N>`, как у Go; в `untrusted` кеша нет. Зеркало Nexus или Artifactory — хост сервиса и
URL в `toolchains.<имя>.env`, пример — в `default.yaml`. URL обязан вести на хост сервиса toolchain,
иначе конфиг не загрузится.

## task

| Поле | По умолчанию | Смысл |
| --- | --- | --- |
| `fork_namespace` | `""` | пространство GitLab для форков (подгруппа или учётка агента). Без него `box task` не запускается. Спрашивает первый `box task` в терминале и пишет в `box.d/task.yaml`; задать в `box.yaml` тоже можно |
| `push_to_project` | `false` | `true` — push в сам проект при пустом `fork_namespace`. Нужна роль Developer, риск выше: пайплайн MR пойдёт в проекте с доступом к dev-секретам Vault |
| `notify_webhook` | `""` | входящий вебхук Mattermost или Slack, только `https`: туда приходит итог фоновой задачи — репо, итог и ссылка на MR, без текста задачи |

## docker

`docker.services` — сервисы, которые добавляются сессиям с `--docker`. По умолчанию хосты Docker Hub.

## machine

| Поле | По умолчанию | Смысл |
| --- | --- | --- |
| `image` | `box-machine:latest` | образ машин |
| `agents` | `[claude, codex, pi]` | агенты в образе: в машину попадают только их LLM |

## tools

Инструменты: `url`, `sha256` (обязателен), `bin`, `dir`, `description`, `services`. Встроенных нет.
Формат архива `box` узнаёт по концу пути в `url`; адрес с параметрами (`?…`) без расширения архива не
принимается. `.tar.xz` распаковывает `/usr/bin/tar` на macOS и `xz` на Linux. `box tools` показывает
«устарел», если `sha256` в конфиге не тот, что у установленного. Подробнее — [инструменты](tools.md).

## resources

| Поле | По умолчанию | Смысл |
| --- | --- | --- |
| `cpus` | `4` | vCPU на VM |
| `memory` | `4G` | память на VM. Освобождённую память VM хосту не возвращает: считай лимит по пику |
| `docker_disk` | `20G` | диск под `/var/lib/docker` при `--docker`. Том проекта (`box-docker-…`) остаётся с размером, с которым создан: после смены `box` предупредит, и сессии пойдут без сохранённых образов, пока том не пересоздан через `box clean state <папка>` |

## Файлы на хосте

| Путь | Что |
| --- | --- |
| `~/.config/box/box.yaml` | твой конфиг |
| `~/.config/box/box.d/` | сгенерированные части конфига |
| `~/.config/box/agents/<имя>/Dockerfile` | образы своих агентов (`box agents add`) |
| `~/.config/box/pi-models.json` | `models.json` для pi в VM, без ключей |
| `~/.config/box/pi-settings.json` | `settings.json` для pi в VM: модель по умолчанию и список Ctrl+P |
| `~/.config/box/pi-<провайдер>-ca.pem` | корпоративный CA провайдера pi (`box pi import`) |
| `~/.config/box/corp-ca.pem` | корпоративный CA |
| `~/.config/box/projects/*.yaml` | настройки проектов (`box project`) |
| `~/.box/bin/` | `box`, `coredns` |
| `~/.box/dns/Corefile` | конфиг резолвера, генерируется — не править |
| `~/.box/logs/dns.log` | лог резолвера: `allow` и `deny` по каждому имени |
| `~/.box/logs/reports/` | отчёты после сессий `box`; старше 90 дней удаляются при записи нового |
| `~/.box/logs/sessions.jsonl` | журнал сессий (`box ps`) |
| `~/.box/logs/sessions/<имя>.log` | вывод сессии в фоне (`box logs`); убирает `box clean session <имя>` |
| `~/.box/logs/policy.log` | запросы, отклонённые правилами `allow`/`deny` и режимом `read_only`; при 8 МБ уходит в `policy.log.1` |
| `~/.box/tools/bin/` | бинарники инструментов |
| `~/.box/tools/pkg/` | инструменты-папки (`--dir`) |
| `~/.box/state/` | блокировки томов кеша Go, хэш собранных образов |
| `~/.box/machine-policy/` | прокси правил машин: порт и пароль, правила (`box machine up`) |
| `~/.box/logs/machine-policy-proxy.log` | вывод службы прокси правил машин |
| `~/Library/LaunchAgents/dev.box.dns.plist` | LaunchAgent резолвера |
| `~/Library/LaunchAgents/dev.box.machine-policy.plist` | LaunchAgent прокси правил машин |
| `~/.microsandbox/` | microsandbox: бинарник, образы, песочницы и их логи |
| Keychain (login) | токены |
