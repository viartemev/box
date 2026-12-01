# box

[![pipeline](https://github.com/viartemev/box/badges/main/pipeline.svg)](https://github.com/viartemev/box/-/pipelines)
[![coverage](https://github.com/viartemev/box/badges/main/coverage.svg)](https://github.com/viartemev/box/-/graphs/main/charts)
![platform](https://img.shields.io/badge/platform-macOS%20Apple%20Silicon-lightgrey)
![go](https://img.shields.io/badge/go-1.26-00ADD8)

## Суть

`box` запускает coding-агента (Claude Code, Codex, pi или своего) в отдельной microVM на твоём Mac.
Агент работает как обычно — правит код, гоняет тесты, ходит в GitLab, Jira и LLM, — но **настоящих
токенов внутри VM нет**. Там только заглушки; настоящий токен подставляет сетевой стек на хосте и
только для хоста, которому этот токен принадлежит.

Зачем: если агент поймает prompt injection из репозитория, зависимости или задачи, украсть токен он
не сможет — токена нет там, где он работает.

- 🔐 **Токенов в VM нет.** Ни в env, ни на диске, ни в памяти. Заглушка, отправленная на чужой хост, блокируется.
- 🌐 **Сеть по allowlist.** Только хосты режима; DNS отвечает NXDOMAIN на остальное и пишет лог.
- 📁 **Хост закрыт.** Видна только папка проекта, `.git` только на чтение, после сессии — отчёт о файлах, которые выполнятся на хосте.
- 🤖 **Любой агент.** Claude Code, Codex и pi из коробки, свой агент из npm — двумя командами.
- 🧩 **Фоновые задачи.** `box task` клонирует репо в VM, делает задачу и открывает draft MR. Мерж — за человеком.
- ⚡ **Быстро.** Старт VM меньше секунды, сборка Go не медленнее, чем на хосте.

## Быстро

Нужны macOS на Apple Silicon, Go и Docker с buildx. Права администратора не нужны.

```sh
git clone https://github.com/viartemev/box.git && cd box
./install.sh                 # microsandbox, CoreDNS, box и box setup по шагам: роль, агенты, сервисы, токены
box doctor                   # проверить, что защита работает

cd ~/Projects/service
box ask "как устроен модуль оплаты?"   # только ответ: папка и сервисы на чтение
box                                    # работать вместе с агентом
```

Дальше — [установка и первая сессия](docs/getting-started.md).

Вместо `install.sh` можно поставить через Homebrew — из своего клона, без tap и без релиза:

```sh
bash scripts/brew-local.sh install   # архив из рабочего дерева → формула → временный tap → brew
box setup                            # один раз: профиль, агенты, токены, резолвер
bash scripts/brew-local.sh uninstall # снять
```

Brew ставит box в свой префикс, состояние — в `<prefix>/var/box`; установка из `install.sh` (`~/.box`)
при этом не трогается: `~/.local/bin` в `PATH` раньше. Запускать `box setup` из brew-сборки, пока
стоит рабочая, нельзя: он перепишет LaunchAgent резолвера на свой путь. Публикация настоящего tap —
в [PUBLISHING.md](PUBLISHING.md).

## Как это работает

```mermaid
flowchart LR
  subgraph host["Mac, твой пользователь"]
    kc[("Keychain<br/>настоящие токены")]
    box["box"]
    dns["CoreDNS :5353<br/>LaunchAgent"]
    subgraph msb["процесс microsandbox"]
      net["сетевой стек VM<br/>• allowlist хостов<br/>• TLS-перехват<br/>• заглушка → токен"]
    end
    subgraph vm["microVM (своё ядро)"]
      agent["агент<br/>GITLAB_TOKEN=$MSB_GITLAB_TOKEN"]
      work[("папка проекта<br/>.git — только чтение")]
    end
  end
  llm["LLM API"]
  gl["GitLab"]
  jira["Jira"]
  other["любой другой хост"]

  kc -->|"токен при старте сессии"| box
  box -->|"запускает"| msb
  agent --> net
  agent -. "DNS" .-> dns
  net -->|"с настоящим токеном"| llm
  net -->|"с настоящим токеном"| gl
  net -->|"с настоящим токеном"| jira
  net -. "заблокировано" .-x other
```

1. Токены лежат в Keychain. Без запроса пароля их читает только сам `box`.
2. `box` запускает microVM через [microsandbox](https://github.com/superradcompany/microsandbox). Настоящие токены получает процесс microsandbox на хосте, а в VM переменная `GITLAB_TOKEN` содержит заглушку `$MSB_GITLAB_TOKEN`.
3. Весь трафик VM идёт через сетевой стек microsandbox. Он пропускает только хосты режима, расшифровывает TLS своим CA и меняет заглушку на токен только в разрешённых заголовках и только для хоста этого токена.
4. DNS для VM отвечает локальный CoreDNS: внутренние имена — корпоративному DNS, разрешённые публичные — внешнему, на остальное NXDOMAIN.

Компоненты и жизненный цикл сессии — в [архитектуре](docs/architecture.md). Что защищено и что нет —
в [модели угроз](docs/security.md).

## Режимы

Четыре режима: чем строже, тем меньше видит агент.

| Команда | Что видит агент | Сеть | При нарушении |
| --- | --- | --- | --- |
| `box [папка]` | папку с записью, `.git` только на чтение | LLM, GitLab, Jira, модули Go | запрос блокируется, пишется в лог |
| `box ask "вопрос"` | папку только на чтение | LLM; GitLab, Jira, модули Go — только чтение | запрос блокируется, пишется в лог |
| `box task "задача"` | ничего с хоста: клон в VM | LLM, GitLab, Jira, модули Go | песочница завершается |
| `box --untrusted [папка]` | папку только на чтение | только LLM | песочница завершается |

```sh
box --agent codex ~/Projects/service     # Codex с записью в папку
box --docker                             # Docker в VM: compose с Postgres, Kafka
box --dry-run                            # что получит агент здесь — без запуска
box task -d "почини флаки-тест TestOrders" # в фоне, репо текущей папки, результат — draft MR
```

Подробно — [режимы работы](docs/usage.md), все флаги — [команды CLI](docs/cli.md).

## Профили и каталог

Профиль — это роль: какие агенты и сервисы `box setup` отмечает по умолчанию. Роли и сервисы берутся
из каталога: встроенный лежит в `catalog/`, выбор меняется в `box setup`, посмотреть — `box profile`.

| Профиль | Агенты | Сервисы |
| --- | --- | --- |
| `dev` — Разработчик | Claude Code, Codex, pi | GitLab, GitHub; PyPI и npm в режиме `box` |
| `analyst` — Аналитик | Claude Code | PyPI в режиме `box` |

Своя компания не форкает box: она кладёт свой каталог поверх встроенного — свои GitLab, Jira,
Confluence, Grafana, свои роли и свой DNS.

```sh
box catalog source git@gitlab.example.corp:infra/box-catalog.git   # каталог компании
box catalog update                                                 # обновить
box catalog none                                                   # вернуться к встроенному
```

Файл с тем же именем заменяет встроенный, остальные добавляются; `box catalog --check <папка>`
проверяет каталог, ничего не ставя. Как написать свой — [каталог](docs/catalog.md).

Заранее: `box setup --profile dev` или `BOX_PROFILE=analyst ./install.sh`.

## Документация

| | |
| --- | --- |
| **Начать** | [Установка и первая сессия](docs/getting-started.md) · [Индекс документации](docs/README.md) |
| **Руководства** | [Режимы работы](docs/usage.md) · [Агенты](docs/agents.md) · [Сервисы и токены](docs/services.md) · [Каталог компании](docs/catalog.md) · [Инструменты](docs/tools.md) · [Машины](docs/machine.md) |
| **Справочник** | [Команды CLI](docs/cli.md) · [Конфигурация](docs/configuration.md) · [Если что-то не так](docs/troubleshooting.md) |
| **Устройство** | [Архитектура](docs/architecture.md) · [Модель угроз](docs/security.md) · [ADR-002: решение и проверки](./ADR-002%20Локальная%20software%20factory%20для%20агентов.md) |

## Главные ограничения

- **macOS на Apple Silicon:** microsandbox использует Hypervisor.framework, токены лежат в Keychain. Linux — [экспериментально](#linux-экспериментально).
- **Код уходит в LLM** по устройству схемы. `box` защищает токены и машину, а не код от провайдера модели.
- **Разрешённый хост — это канал наружу.** Со своей учёткой агент может что-то опубликовать на разрешённом хосте. Не добавляй режимам лишних сервисов.
- **Код агента — непроверенный код.** Читай MR перед мержем и смотри отчёт после сессии, прежде чем что-то запускать на хосте.

Полный список — в [модели угроз](docs/security.md#чего-box-не-гарантирует).

## Linux (экспериментально)

`box` собирается и ставится на Linux x86_64 и aarch64 с KVM: `./install.sh` берёт сборки
microsandbox и CoreDNS для Linux. **На настоящем Linux с KVM `box` не запускали:** песочницы, подмена
токенов и allowlist сети там не проверены.

Что проверено в контейнере Debian (aarch64, systemd, без KVM): `install.sh` ставит msb, libkrunfw и
CoreDNS и собирает `box`; `box setup` запускает резолвер как `systemd --user`, он отвечает по
allowlist и поднимается после падения; `box login` и `box logout` работают с gnome-keyring;
`box doctor` проверяет `/dev/kvm` и хранилище токенов. На x86_64 — только сборка и тесты.

Чем Linux отличается от Mac:

- **Токены — в Secret Service через `secret-tool`** (libsecret: gnome-keyring, KeePassXC). Это
  слабее Keychain: у Secret Service нет списка программ с доступом. Пока связка ключей открыта, любой
  процесс пользователя читает токен командой `secret-tool lookup service box account gitlab`. На Mac
  токен виден процессам пользователя только в окружении `msb` во время сессии, здесь — всегда. Тем
  более нужны токены учётки агента с короткой жизнью и минимальными правами. В сообщениях `box`
  хранилище по-прежнему называется Keychain.
- **Сервер без GUI.** Нужны D-Bus сессия и открытая связка ключей. Проверено так: пакеты
  `libsecret-tools gnome-keyring dbus-user-session`, затем
  `printf '%s' "$пароль" | gnome-keyring-daemon --replace --unlock --components=secrets` — создаёт
  или открывает связку `login`. После перезагрузки связку нужно открыть снова, иначе `box` скажет,
  что она заблокирована. Токенов в файле `box` не хранит: это хуже, и решать это владельцу (вариант —
  файл `0600` у служебного пользователя, как в варианте А из ADR).
- **Резолвер** — unit `~/.config/systemd/user/box-dns.service`, лог в `~/.box/logs/dns.log`. Нужен
  пользовательский systemd: обычный вход по ssh или в консоль. Чтобы резолвер работал и без входа —
  `loginctl enable-linger`. Не проверено: не занят ли порт `5353` (на десктопе его слушает avahi);
  если занят, задайте другой `dns.listen` в `box.yaml`.
- **KVM:** нужен `/dev/kvm` на чтение и запись (группа `kvm`), на облачной VM — вложенная
  виртуализация. msb собран под glibc 2.28+.
- **Корпоративный CA** — из файла: `CORP_CA_FILE=/путь/к/ca.pem ./install.sh`.
- **Архитектура VM совпадает с хостом.** Образы собираются для неё, а свои инструменты
  (`box tools add`) на x86_64 нужны в сборке linux/amd64.

## Участие

Баги и идеи — в [issues](https://github.com/viartemev/box/-/issues), как собрать и
проверить изменения — в [CONTRIBUTING.md](CONTRIBUTING.md). Об уязвимостях пиши напрямую, не в
публичный issue: [SECURITY.md](SECURITY.md).
