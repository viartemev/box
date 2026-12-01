# Архитектура

## Суть

`box` — CLI на хосте плюс три внешних части: microsandbox (`msb`) с сетью и microVM, CoreDNS как
split-резолвер и Keychain с токенами. Всё остальное — конфиг, образы и правила, из которых собирается
команда `msb run`.

Три вопроса, на которые отвечает этот документ: **из чего состоит** (компоненты), **как проходит
сессия** (жизненный цикл), **где это в коде** (карта репозитория). Почему решения именно такие — в
[ADR-002](../ADR-002%20Локальная%20software%20factory%20для%20агентов.md). Что защищено, а что нет —
в [модели угроз](security.md).

## Быстро

```bash
box ~/Projects/service      # ЖЦ сессии: config.Load → sandbox.Check → DNS → токены → msb run → отчёт

cmd/box/                    # CLI
internal/sandbox/           # команда msb со всеми обязательными флагами
internal/policy/            # прокси правил по методу и пути
internal/config/            # конфиг и его проверки
images/                     # образы и хуки внутри VM
catalog/                   # профили для box setup
```

## Принципы

Шесть правил, на которых держится всё остальное. Изменение, которое нарушает одно из них, требует
нового решения в ADR.

1. **Настоящий токен никогда не попадает в VM.** Ни в env, ни на диск, ни в файлы конфигурации агента. В VM — только заглушка, токен подставляет сетевой стек на хосте.
2. **Защита не настраивается.** Allowlist, TLS-перехват, список заголовков для подстановки, DNS через резолвер, `.git` только на чтение добавляются в `sandbox.Build` безусловно. Конфиг может расширить список хостов, но не выключить механизм.
3. **Один источник для сети и DNS.** И `--net-rule` песочницы, и `Corefile` резолвера генерируются из одного `services`. Разойтись они не могут.
4. **Ядро не знает имён агентов.** Агент, сервис и инструмент — записи в конфиге. Особенности подписок живут в драйверах авторизации, названных по схеме (`chatgpt-oauth`), а не по агенту.
5. **Конфиг только с хоста.** `box` не читает конфиг из репозитория: в режиме `box` агент пишет в папку и добавил бы себе хост в allowlist.
6. **Отказ — закрытый.** Неизвестная команда, неподходящая папка, личный PAT там, где `box` перевыпускает токен (`rotate: gitlab-pat`), настоящий ключ в файле агента — ошибка, а не предупреждение. Вызов [bb](machine.md) (внешний оркестратор агентов, работает через плагин box-bb) без треда уходит в VM с пустой папкой, а не на хост.

## Компоненты

```mermaid
flowchart TB
  subgraph host["Mac, пользователь разработчика"]
    direction TB
    cli["box CLI<br/>(cmd/box)"]
    kc[("Keychain<br/>токены")]
    cfg[("~/.config/box<br/>box.yaml, box.d/ (с профилем)")]
    tools[("~/.box/tools/bin<br/>бинарники инструментов")]
    dns["CoreDNS<br/>LaunchAgent dev.box.dns<br/>127.0.0.1:5353"]
    docker["Docker<br/>(только сборка образов)"]
    proxy["прокси правил<br/>127.0.0.1, метод и путь"]
    subgraph msb["msb — процесс microsandbox"]
      netstack["сетевой стек:<br/>allowlist · TLS-перехват · подстановка"]
      vmm["libkrun VMM"]
    end
    subgraph vm["microVM"]
      entry["box-entry<br/>+ хуки entry.d"]
      agent["агент<br/>claude / codex / pi / свой"]
      work[("/work<br/>папка проекта")]
      gocache[("тома msb: кеш Go,<br/>история агента, Docker")]
    end
  end
  ext["LLM · GitLab · Jira · прокси Go · Docker Hub"]
  upstream["корпоративный и публичный DNS"]

  cfg --> cli
  kc --> cli
  cli -- "Corefile (reload)" --> dns
  cli -- "docker build → docker save → msb load" --> docker
  cli -- "msb run, env: настоящие токены" --> msb
  vmm --> vm
  tools -. "только чтение, /opt/box/tools" .-> vm
  entry --> agent
  agent --> netstack
  agent -. DNS .-> dns
  dns --> upstream
  netstack --> ext
  netstack -. "хосты с allow/deny, read_only" .-> proxy
  proxy --> ext
```

| Компонент | Что делает | Где |
| --- | --- | --- |
| **`box` CLI** | читает конфиг и токены, готовит окружение, собирает команду `msb` и запускает её; после сессии — отчёт | `cmd/box` |
| **Keychain** | хранит токены. `box` пишет их через Security.framework, поэтому без запроса пароля их читает только `box`. Через `security(1)` любой процесс прочитал бы их, вызвав `security` | `internal/keychain` |
| **microsandbox (`msb`)** | поднимает microVM со своим ядром (libkrun на Hypervisor.framework) и держит её сетевой стек. Версия и sha256 закреплены в `internal/deps/deps.lock`: по нему ставит `install.sh` и сверяет `box doctor` | внешний, 0.7.14 |
| **Прокси правил** | проверяет метод и путь запросов к хостам с `allow`/`deny` и в режиме `read_only`. Горутина процесса `box`, который ведёт сессию. Подробно — [правила по методу и пути](policy-proxy.md) | `internal/policy`, `cmd/box/policy.go` |
| **CoreDNS** | split-резолвер для VM: внутренние имена → корпоративный DNS, разрешённые публичные → внешний, остальное → NXDOMAIN; лог каждого запроса | `internal/dns`, внешний 1.15.0 |
| **Образы** | `box-base` и образы агентов поверх него. Исходники вшиты в бинарник (`go:embed`) | `images/` |
| **`box-entry`** | точка входа VM: при `--docker` поднимает `dockerd`, запускает хуки и агента от пользователя `agent` | `images/base` |
| **Учётка GitLab** | чей токен сохранён в `box login gitlab`: по умолчанию — личный PAT разработчика, безопаснее — отдельный пользователь `agent-<логин>` с ролью Reporter и `rotate: gitlab-pat` ([сервисы](services.md#gitlab-личный-токен-или-учётка-агента)). Что агенту можно в GitLab, решает сервер, а не `box` | GitLab |

## Жизненный цикл сессии

```mermaid
sequenceDiagram
  autonumber
  participant U as разработчик
  participant B as box
  participant K as Keychain
  participant D as CoreDNS
  participant M as msb
  participant V as VM
  U->>B: box ~/Projects/service
  B->>B: config.Load: default.yaml + профиль + box.yaml + box.d/*.yaml, проверка
  B->>B: sandbox.Check: режим, агент, папка — до того, как трогать хост
  B->>D: dns.EnsureCurrent: Corefile из services, reload при изменении
  B->>K: rotateGitLab: перевыпуск PAT раз в сутки (rotate: gitlab-pat)
  B->>B: ensureLogin, ensureImage (собрать недостающий образ)
  B->>K: токены сервисов режима, драйверы auth
  B->>B: тома (кеш Go, история агента, Docker)
  B->>B: прокси правил (allow/deny, read_only)
  B->>B: снимок папки (режим box), sandbox.Build: флаги msb, env с токенами
  B->>B: токен GitLab жив? (rotate: gitlab-pat)
  B->>M: msb run … (токены — в env процесса msb)
  M->>V: загрузка VM, монтирование
  V->>V: box-entry: dockerd?, entry.d хуки
  V->>V: агент
  V-->>M: выход
  M-->>B: код возврата
  B->>B: сводка: нарушения из runtime.log, deny из dns.log
  B->>B: токен GitLab жив? отчёт по снимку
  B->>M: msb rm (кроме task при сбое и -d)
```

Код: `session` и `launch` в `cmd/box/session.go`, `prepare` в `cmd/box/prepare.go`, `startPolicy` в `cmd/box/policy.go`,
`runReported` в `cmd/box/report.go`, `sandbox.Build` в `internal/sandbox/sandbox.go`.

С `-d` (`box task -d`, `box ask -d`) сессия та же, только ведёт её отдельный процесс `box __session`:
`box` проверяет аргументы, вход и образ в терминале, передаёт процессу описание сессии (без токенов —
их он читает из Keychain сам) и сразу возвращает управление. Дальше тот же `runSession`: тома кеша,
прокси правил, журнал, сводка, `msb rm`. Терминал заменяет лог `~/.box/logs/sessions/<имя>.log`
(`box logs`), а в конце приходит уведомление. Пока процесс жив, он держит блокировку на логе: по ней
`box logs -f` узнаёт, что сессия закончилась.

Ctrl-C доходит до агента через терминал, а `box` ждёт, чтобы убрать песочницу. Закрытое окно
терминала (SIGHUP) обрабатывается так же: иначе песочница осталась бы вместе с диском.

## Сеть

Вся сеть VM проходит через сетевой стек `msb` на хосте. `sandbox.Build` собирает флаги так
(сокращено, режим `box`, агент `claude`, профиль `dev`: у GitLab есть правила `deny`):

```sh
msb run --name box-box-153012-a1b2 -c 4 -m 4G \
  --no-net --net-rule allow@dns --dns-nameserver 127.0.0.1:5353 --tls-intercept \
  --tls-upstream-ca-cert-for gitlab.example.corp=~/.box/policy-ca/ca.pem \
  --proxy http://127.0.0.1:<порт> --http-connect-username box \
  --http-connect-password-env BOX_POLICY_PASSWORD \
  --net-rule allow@api.anthropic.com:tcp:443 \
  --secret 'CLAUDE_CODE_OAUTH_TOKEN:headers=[Authorization,x-api-key]@api.anthropic.com' \
  --net-rule allow@gitlab.example.corp:tcp:443 \
  --secret 'GITLAB_TOKEN:headers=[Authorization,PRIVATE-TOKEN]@gitlab.example.corp' \
  … \
  --no-dns-rebind-protection --secret-violation-action block-and-log \
  -e BOX_SERVICES='[…]' \
  -v ~/Projects/service:/work:uid=1000,gid=1000 \
  -v ~/Projects/service/.git:/work/.git:ro,uid=1000,gid=1000 -w /work \
  --pull never box-claude:latest -- claude --dangerously-skip-permissions
```

| Флаг | Зачем |
| --- | --- |
| `--no-net` + `--net-rule allow@<хост>:tcp:<порт>` | allowlist: только хосты сервисов режима. Закрыты чужие хосты, IP напрямую, loopback хоста, подмена SNI и `Host` |
| `--tls-intercept` | без перехвата строгий allowlist по имени не пропускает даже разрешённый хост; с ним `msb` видит заголовки и подставляет токен |
| `--secret ENV:headers=[…]@host` | в VM `ENV` содержит заглушку `$MSB_ENV`; на выходе к `host` она меняется на настоящее значение, **только** в перечисленных заголовках. Без списка токен подставился бы в любой заголовок и вернулся бы агенту эхом |
| `--tls-upstream-ca-cert-for` | корпоративный CA (`upstream_ca` сервиса) для внутренних хостов; у хоста с правилами — CA прокси правил, а настоящий сервер по `upstream_ca` проверяет прокси. Проверка сертификатов не отключается |
| `--proxy` + `--http-connect-*` | только если у сервисов сессии есть `allow`/`deny` или режим `read_only`: `msb` ведёт все соединения через прокси правил `box` на `127.0.0.1` с паролем сессии (он, как токены, — в env процесса `msb`) |
| `--dns-nameserver 127.0.0.1:5353` | DNS только через резолвер `box` |
| `--no-dns-rebind-protection` | только если в сессии есть сервис с `dns: corp`: внутренние хосты резолвятся в `10.x`, такие ответы `msb` по умолчанию отбрасывает. Флаг действует на всю сессию, allowlist продолжает действовать |
| `--secret-violation-action` | что делать с заглушкой, отправленной не на свой хост: `block-and-terminate` (`untrusted`, `task`) или `block-and-log` (`box`, `ask`, `bb`) |
| `--pull never` | локальные образы (`box-claude:latest`) никогда не скачиваются из Docker Hub: под таким именем там может лежать что угодно |

Подстановка работает и внутри `Authorization: Basic`: `msb` раскодирует base64, меняет заглушку и
кодирует обратно. На этом держится `git push`:

```mermaid
sequenceDiagram
  participant A as агент в VM
  participant N as сетевой стек msb (хост)
  participant G as gitlab.example.corp
  A->>N: POST /git-receive-pack<br/>Authorization: Basic base64(oauth2:$MSB_GITLAB_TOKEN)
  Note over N: хост в allowlist? ✓<br/>заглушка в разрешённом заголовке? ✓<br/>раскодировать Basic, подставить токен
  N->>G: Authorization: Basic base64(oauth2:glpat-…настоящий)
  G-->>N: 200 OK
  N-->>A: 200 OK (в ответе токена нет)
```

Git получает заглушку через credential helper `git-credential-box`, и только для git-хостов сессии
(`kind: gitlab` и `git: true`, `BOX_GIT_HOSTS`), каждому — его собственную. SSH-адреса этих хостов
переписываются на HTTPS (`git-https.sh`): SSH из VM не работает.

## DNS

```mermaid
flowchart LR
  vm["VM"] -- ":5353" --> core["CoreDNS"]
  core -- "имя сервиса с dns: corp" --> corp["корпоративный DNS"]
  core -- "имя сервиса с dns: public" --> pub["1.1.1.1 · 77.88.8.8 · 8.8.8.8"]
  core -- "всё остальное" --> nx["NXDOMAIN + deny в логе"]
```

- **Зачем свой резолвер.** Корпоративный DNS не отвечает на публичные имена, публичный не знает внутренних, а разделять DNS по доменам `msb` не умеет: из нескольких `--dns-nameserver` он берёт первый ответ, даже пустой.
- **Утечка через DNS закрыта.** Имя вида `<данные>.attacker.example` получает NXDOMAIN и до сервера атакующего не доходит. Поддомены разрешённых имён уходят к тому же серверу, что и само имя.
- **Аудит.** Каждый запрос пишется в `~/.box/logs/dns.log` (`allow corp`, `allow public`, `deny`). Из него `box` берёт заблокированные имена для сводки после сессии.
- **Обновление.** `Corefile` (`~/.box/dns/Corefile`) генерируется из `services` перед каждой сессией. Изменённый файл резолвер перечитывает сам (плагин `reload`), без перезапуска: на нём держатся идущие сессии и машины. LaunchAgent перезапускается, только если резолвер не отвечает, не перечитал файл или его лог пора ротировать.
- **Апстримы** (`dns.corp`, `dns.public`) — списки; CoreDNS берёт первый живой (`policy sequential`, `health_check`).

## Файловая система

| Режим | Что смонтировано |
| --- | --- |
| `ask`, `untrusted` | папка проекта в `/work`, только чтение |
| `box` | папка проекта в `/work` с записью; поверх — `.git` и вложенные `.git` только на чтение; если вложенных больше 32, сессия не стартует |
| `task` | ничего с хоста; клон в `/home/agent/work` внутри VM |
| `exec` | как `box`, но по тому же пути, что на хосте; для worktree — ещё основной `.git` только на чтение, если это `<репо>/.git`, он проходит `checkWorkdir`, а его `worktrees/<имя>/gitdir` указывает обратно на эту папку; иначе сессия не стартует |
| `--mount` | ещё папки с хоста в `/mnt/…` или `/home/agent/…` (не в скрытые): по умолчанию только чтение; с записью — только в режиме `box`, и `.git` в них только на чтение. Те же проверки `checkWorkdir`; в `task` нельзя |
| все | `~/.box/tools` → `/opt/box/tools` и личный слой `~/.config/box/home/<агент>` → `/opt/box/home` только на чтение; том кеша Go `box-go-cache-<N>` → `/var/cache/go`, если в сессии есть прокси модулей и она не в фоне; при `--docker` — ext4-диск под `/var/lib/docker` |
| `ask`, `untrusted`, `box` | ещё том истории агента `box-state-<агент>-<хэш папки>` → `/var/lib/box-state` (кроме `--fresh` и `-d`); в `box` с `--docker` `/var/lib/docker` — том проекта `box-docker-<хэш папки>` (кроме `--fresh`) |

Файлы монтируются как принадлежащие пользователю `agent` (uid 1000). `checkWorkdir` отказывает, если
папка — домашняя (или выше) или пересекается с `~/.config`, `~/.box`, `~/.microsandbox`, `~/Library`,
`~/.ssh` и другими папками с ключами и кодом, который выполняет хост: `~/.local`, `~/bin`, настройки
агентов и редакторов, облачные и пакетные креды, менеджеры версий, `/opt/homebrew`, `/usr/local`
(список — `hostDirs` в `internal/sandbox/workdir.go`). Папка, которая сама `.git` или лежит внутри
него, тоже не принимается — ни рабочей, ни в `--mount` (`checkFolder`). Выйти из смонтированной папки
по симлинку агент не может (проверено в спайке).

Снимок для отчёта после сессии (`sandbox.TakeSnapshot`) запоминает inode и ctime файлов: из VM их не
подделать, в отличие от mtime. Правила, какие файлы попадают в отчёт, — `hostExecuted` в
`internal/sandbox/report.go`.

## Образы

```mermaid
flowchart BT
  node["node:22-bookworm-slim<br/>@digest"]
  base["box-base<br/>git · glab · Go · Docker · jq · ripgrep<br/>пользователь agent, box-entry, хуки"]
  claude["box-claude"]
  codex["box-codex"]
  pi["box-pi"]
  custom["свой агент<br/>~/.config/box/agents/&lt;имя&gt;/Dockerfile"]
  machine["box-machine<br/>все агенты для машин"]
  node --> base
  base --> claude & codex & pi & custom
  base --> machine
```

- **Сборка:** `docker build` → `docker save` → `msb load`. Docker нужен только для сборки, VM запускает `msb`.
- **Закреплено всё:** базовые образы — по digest, Claude Code, Codex и pi — по версии в `ARG`.
- **Исходники вшиты в бинарник** (`images/images.go`, `go:embed`), поэтому `box images build` работает без клона репозитория. Образы собираются по одному, по требованию: образ агента — при его первом запуске или в `box setup` для выбранных агентов, образ машин — `box images build --machine`. После сборки `box` пишет хэш исходников этого образа в `~/.box/state/images-hash` (строка на образ); если образ устарел, сессия с ним предупреждает, `box doctor` показывает ошибку, а `box images build` без аргументов пересобирает только устаревшие.
- **Недостающий образ** агента собирается при первом запуске (`ensureImage`). Автообновления и телеметрия во всех образах выключены.

### Старт VM

`box-entry` (от root):

1. при `BOX_DOCKER=1` запускает `dockerd` и ждёт его до 30 с;
2. отдаёт томам кеша Go и истории агента владельца `agent`, подключает тома кешей пакетных менеджеров;
3. выполняет хуки `/etc/box/entry.d/*.sh` от `agent` по имени (`00-box-state.sh` и `01-box-home.sh` — первыми);
4. запускает команду агента через `setpriv` от `agent`, сохраняя окружение (заглушки и `BOX_*`).

| Хук | Что делает |
| --- | --- |
| `00-box-state.sh` | история агента между сессиями: папки из `BOX_STATE` (`agents.<имя>.state`, например `~/.claude/projects`) — симлинки в том проекта `BOX_STATE_DIR`. Без тома ничего не делает. Ошибка не останавливает старт |
| `01-box-home.sh` | личный слой `~/.config/box/home/<агент>/` (с хоста, только чтение) копирует в `$HOME`; JSON, который уже есть в образе, сливается. Ошибка не останавливает старт |
| `git-https.sh` | SSH-адреса git-хостов сессии (`BOX_GIT_HOSTS`) → HTTPS; `~/.netrc` с заглушкой для `go get` |
| `box-services.sh` | из `BOX_SERVICES` и `BOX_TOOLS` пишет `~/.box/services.{md,json}` и блок «Environment + сервисы + инструменты» в файлы инструкций агента (`BOX_INSTRUCTIONS`). Ошибка хука не останавливает старт |
| `box-files.sh` | кладёт файлы конфигурации агента (`agents.<имя>.files`) из `BOX_FILES`, права `0600` |
| `box-mcp.sh` | регистрирует удалённые MCP-серверы (`mcp:` в конфиге, `BOX_MCP`) в конфигах агентов по формату из `BOX_MCP_CONFIG`; в конфиг попадает ссылка на переменную с заглушкой. Ошибка не останавливает старт |
| `codex-auth.sh` | (образ codex) собирает `~/.codex/auth.json` из заглушки access-токена и id-токена без подписи; ошибка останавливает старт |

Хук не знает, какие бывают агенты: пути к файлам инструкций приходят из конфига.

## Токены на хосте

```mermaid
flowchart LR
  login["box login &lt;секрет&gt;"] --> kc[("Keychain")]
  kc --> static["статический секрет<br/>(GitLab, Jira, Claude, свои)"]
  kc --> driver["драйвер auth<br/>chatgpt-oauth"]
  driver -- "refresh за сутки до истечения" --> kc
  static --> env["env процесса msb"]
  driver --> env
  rotate["rotateGitLab<br/>раз в сутки, rotate: gitlab-pat"] -- "/personal_access_tokens/self/rotate" --> kc
```

- **Статические секреты** читаются из Keychain как есть. `strip_prefix` и `expose` нужны pi: он узнаёт OAuth-токен по префиксу `sk-ant-oat01-`, поэтому в VM лежит `sk-ant-oat01-<заглушка>`, а на выходе подставляется остаток токена.
- **Драйверы авторизации** (`internal/auth`) — для схем, которые конфигом не описать. Сейчас два: `chatgpt-oauth` для Codex и `command` — токен выдаёт команда на Mac при старте сессии (`token_command`, например `gcloud auth print-access-token`). Refresh-токен живёт только на хосте, `box` обновляет access-токен за сутки до истечения, а в VM кладёт заглушку и id-токен без подписи (email, тариф). Обновить токен изнутри VM нельзя.
- **Ротация GitLab** (`internal/gitlab`) — только для сервиса с `rotate: gitlab-pat` (учётка агента; личный PAT по умолчанию не перевыпускается): раз в сутки, срок нового токена 7 дней. Пока идут другие сессии или машины, токен не трогается, кроме случая, когда до истечения меньше двух суток. Перед ротацией `box` проверяет через `GET /user`, что токен принадлежит учётке агента, а не человеку и не администратору.

Пока сессия идёт, настоящий токен лежит в окружении процесса `msb` (а с прокси правил — ещё и в
памяти прокси `box`: `msb` подставляет токен до него), и процессы твоего пользователя могут его
увидеть (`ps -E`). Это принятый риск варианта Б, см. [модель угроз](security.md#остаточные-риски).

## Конфигурация

```mermaid
flowchart LR
  def["internal/config/default.yaml<br/>(вшит в бинарник)"] --> merge(("слияние<br/>по полям"))
  profile["~/.config/box/box.d/00-profile.yaml<br/>профиль: роль и её сервисы (box setup)"] --> merge
  user["~/.config/box/box.yaml"] --> merge
  gen["~/.config/box/box.d/*.yaml<br/>service add · agents add · tools add · pi import"] --> merge
  merge --> validate["проверка:<br/>хосты, env, заголовки, агенты, режимы"]
  validate --> cfg["Config"]
```

Слои накладываются по порядку: встроенный конфиг, профиль, `box.yaml`, остальные файлы `box.d/` по
имени. Сервисы и агенты сливаются по полям, списки заменяются целиком. Режимы встроены: слой с
`modes:` — ошибка. Профиль — это роль (`dev`, `analyst`): `box setup` собирает его из вшитого в
бинарник каталога `catalog/` — `company.yaml`, `config` роли и выбранные сервисы
(`cmd/box/catalog.go`). Команды, которые пишут в `box.d/`, сначала проверяют итоговый конфиг в памяти
и только потом пишут файл, под общей блокировкой. Полный справочник — [конфигурация](configuration.md).

## Устройство репозитория

```text
cmd/box/              CLI: режимы, login, setup, doctor, agents, tools, service, pi; exec и bb
  main.go             таблица команд, справка, run
  session.go          session, launch, exec, runPlan, итог сессии (sessionEnd)
  prepare.go          prepare: секреты, кеши Go и тулчейнов
  signals.go          signalGuard: Ctrl-C во время запуска и откат шагов
  ps.go               box ps, box logs
  login.go            box login|logout, ротация GitLab PAT
  clean.go            box clean
  dryrun.go           box --dry-run: что получит агент, без запуска
  journal.go          журнал сессий ~/.box/logs/sessions.jsonl, последние сессии в box ps
  task.go             box task: флаги, итог задачи, уведомления
  policy.go           запуск прокси правил сессии и службы прокси машин
  background.go       сессии в фоне (-d): процесс box __session, его лог и итог
  report.go           снимок до сессии и отчёт после
  summary.go          сводка: нарушения из runtime.log msb и deny из dns.log
  state.go            тома истории и Docker (box state)
  wizard.go           мастер box setup: профиль, агенты, сервисы, входы; выбор форка при первом box task
  catalog.go, profile.go  профили: вшитый каталог catalog/, запись 00-profile.yaml, box profile
  corpca.go, verify.go    корпоративный CA из Keychain; проверка токена запросом verify
  setup.go            doctor, сборка образов
  agents.go           box agents, выбор агента при первом запуске
  service.go          box service add|set|rm|list
  tools.go            box tools: скачивание, sha256, установка
  pi.go               box pi import|model
  machine.go          box machine: машины для плагинов (bb: box-bb)
internal/config/      box.yaml, box.d/, встроенный default.yaml, проверки
internal/sandbox/     команда msb (все обязательные флаги), монтирование, машины, снимок и отчёт, тома
internal/policy/      прокси правил по методу и пути, его CA
internal/keychain/    Keychain через Security.framework (cgo)
internal/dns/         Corefile и LaunchAgent для CoreDNS
internal/gitlab/      ротация PAT, проверка учётки агента и её ролей в проектах
internal/auth/        драйверы схем входа (chatgpt-oauth, command)
internal/deps/        deps.lock: закреплённые версии и sha256 microsandbox и CoreDNS
scripts/              bump-deps.sh: новая версия microsandbox или CoreDNS в deps.lock
internal/codex/       хранение и обновление входа Codex на хосте
catalog/             профили для box setup, вшиты в бинарник: company.yaml, services/, roles/ (dev, analyst)
images/               Dockerfile и скрипты образов: base (git, glab, Go, make, gcc, python3, Docker, box-task), claude, codex, pi, bb
dns/                  Corefile для ручного запуска и selftest
install.sh            установка без прав администратора
selftest.sh           подробные проверки защиты на живом microsandbox
agentproxy-test.sh    проверка варианта А: microsandbox под отдельным пользователем
```
