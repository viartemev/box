# Агенты

## Суть

Агент в `box` — запись в конфиге: образ, команда, LLM-сервис и файл инструкций. Ядро `box` имён
агентов не знает. Из коробки три — Claude Code, Codex, pi; своего с API-ключом подключают двумя
командами.

| Агент | Подписка | Как устроен вход |
| --- | --- | --- |
| `claude` — Claude Code | Claude Pro/Max | токен из `claude setup-token` живёт год; в VM заглушка в `CLAUDE_CODE_OAUTH_TOKEN` |
| `pi` | Claude Pro/Max (тот же токен) или [свои провайдеры](#свои-провайдеры-моделей-для-pi) | pi узнаёт OAuth-токен по префиксу, поэтому в VM лежит `ANTHROPIC_OAUTH_TOKEN=sk-ant-oat01-<заглушка>`, на выходе подставляется остаток токена. Со своими провайдерами подписка не обязательна: хватит ключа любого из них |
| `codex` — Codex | ChatGPT Plus/Pro | refresh-токен только на хосте. `box` обновляет access-токен за сутки до истечения. В VM — заглушка и копия id-токена без подписи (email, тариф); обновить токен изнутри VM нельзя |

## Быстро

```sh
box agents                 # агенты: готов, нет входа или образ соберётся при первом запуске
box agents default codex   # агент по умолчанию вместо claude
box --agent pi             # на одну сессию
box login claude           # вход (для codex: codex login && box login codex)
```

Если образа агента нет, `box` собирает только его (нужен Docker).

## Выбор агента

Если у агента по умолчанию нет входа, простой `box` в терминале спросит:

```text
$ box                                   # у claude нет входа, у codex есть
У claude нет входа, а у codex есть. Запускать codex по умолчанию? [Y/n]

$ box                                   # входа нет ни у кого
Какого агента запускать?
  1) claude   Claude Code, подписка Claude Pro/Max
  2) codex    Codex, подписка ChatGPT Plus/Pro — найден вход на этом Mac
  3) pi       pi, модели Claude по подписке или свои провайдеры моделей
Номер [2]:
```

Выбор запоминается как агент по умолчанию, и `box` сразу запускает вход. Вопрос задаётся только в
терминале и когда агент не выбран: с `--agent`, с `agent` в настройках проекта (`box project`), в
`box exec` и для bb агент берётся как указан.

Во всех образах выключены автообновления и телеметрия. Агент работает без запросов на подтверждение
действий (`--dangerously-skip-permissions` и аналоги): границы задаёт песочница.

## Свой агент

Агента с API-ключом из npm подключают двумя командами — сервис для его LLM и сам агент:

```sh
box service add openai --host api.openai.com --env OPENAI_API_KEY \
  --description "LLM opencode" --mode none         # LLM только этого агента
box login openai
box agents add opencode --npm opencode-ai --llm openai \
  --command "opencode" --task-command "opencode run {prompt}" \
  --instructions ~/.config/opencode/AGENTS.md \
  --env OPENCODE_MODEL=anthropic/claude-sonnet-4 \
  --description "opencode, ключ OpenAI"
box --agent opencode
```

| Флаг | Смысл |
| --- | --- |
| `--npm` | пакет, который ставится в образ поверх `box-base` |
| `--pip` | вместо `--npm`: пакет PyPI (`пакет` или `пакет==версия`), ставится в свой venv `/opt/<имя>` |
| `--binary`, `--sha256`, `--bin` | вместо `--npm`: сборка linux/arm64 по https — бинарник, `.tar.gz` или `.zip`; `--sha256` обязателен, `--bin` — путь к бинарнику в архиве |
| `--dockerfile` | вместо `--npm`: своя папка с `Dockerfile` (`ARG BASE=box-base:latest`, `FROM ${BASE}`); `box` на неё ссылается и ничего туда не пишет |
| `--llm` | сервис LLM агента. С `--mode none` у сервиса его получает только этот агент |
| `--command` | команда интерактивной сессии (без shell); по умолчанию — имя агента |
| `--task-command` | команда для `box task` и `box ask`; `{prompt}` заменяется текстом задачи или вопросом |
| `--instructions` | файл инструкций, который агент читает сам: туда `box` допишет сервисы и инструменты. Без него агент о них не узнает |
| `--description` | показывается в `box agents` и при выборе агента |
| `--env KEY=value` | обычная переменная агента в VM: адрес API, модель, флаги. Можно несколько раз |

`--env` попадает в VM как есть и видно агенту. **Секреты сюда не кладутся**, для них сервисы
(`box service add`). Если значение содержит токен сессии, VM не запустится.

`box agents add` пишет `~/.config/box/agents/<имя>/Dockerfile` (`FROM box-base` + установка из
`--npm`, `--pip` или `--binary`; с `--dockerfile` — не пишет) и запись в
`~/.config/box/box.d/agents.yaml`. Образ собирается при первом запуске, Dockerfile можно править.
`box agents rm <имя>` убирает агента.

**Агентов с подпиской (OAuth) так подключить нельзя.** У каждой подписки своя схема входа, и она
живёт в `box` как драйвер (`services.<имя>.auth`): Codex, например, обновляет refresh-токен на хосте
и собирает `auth.json` с id-токеном без подписи. Такие агенты добавляет релиз `box`. Почему так —
раздел «Подключаемые агенты и инструменты» в
[ADR-002](../ADR-002%20Локальная%20software%20factory%20для%20агентов.md).

### Агент в конфиге

То же можно описать руками в `~/.config/box/box.yaml`:

```yaml
agents:
  opencode:
    description: "opencode, ключ OpenAI"
    image: box-opencode:latest
    build: ~/.config/box/agents/opencode    # папка с Dockerfile FROM box-base
    command: [opencode]
    task_command: [opencode, run, "{prompt}"]
    llm: openai
    instructions: [~/.config/opencode/AGENTS.md]
```

Все поля — в [конфигурации](configuration.md#agents).

## Свои провайдеры моделей для pi

Без своих провайдеров pi в VM ходит в Claude по подписке. Провайдеры, уже настроенные в pi на этом
компьютере (`~/.pi/agent/models.json`, например компания или Experiential Labs), переносит `box setup`,
если отмечен pi:

```text
  pi — модели
    2 провайдера, 8 моделей:
      experientiallabs   api.experientiallabs.ai                        ключ в файле
      corp               llm.corp.example.corp · корп. DNS и CA        ключ в файле
    ○ в Ctrl+P не будет deepseek/deepseek-v4-pro: их провайдеров в VM нет
    Перенести их в песочницу вместе с ключами? [Y/n]
    ✓ experientiallabs — ключ сохранён в Keychain
    ✓ corp — ключ сохранён в Keychain

Модель pi по умолчанию  ↑↓ — выбрать, Enter — дальше
    Claude по подписке                          вход есть
    experientiallabs/deepseek-v4.1-flash-1017   ключ есть
    …
  ❯ corp/Flash                   ключ есть
    ✓ pi начнёт с corp/Flash
```

Ключ из файла попадает в Keychain, в VM — только заглушка. Если ключа в файле нет (`$ПЕРЕМЕННАЯ`,
`!команда`), мастер просит ввести его. Без мастера то же делают команды:

```sh
box pi import --store-keys     # перенести провайдеров вместе с ключами из models.json
box login pi-corp            # или ключ провайдера руками
box pi model                   # модели с ключами; в терминале — выбор модели по умолчанию
box pi model corp/Flash   # или сразу: <провайдер>/<модель> | claude
box --agent pi -- --model experientiallabs/kimi-k3:high   # другая модель на одну сессию
```

Первый `box pi import` берёт модель по умолчанию из `settings.json` pi на хосте, следующие сохраняют
выбор, сделанный для box. Внутри сессии модель меняют как обычно в pi: `/model` и Ctrl+P. Ключ нужен
только провайдеру модели, с которой pi начинает, вход `claude` — если это Claude.

Что делает `box pi import`:

- пишет `~/.config/box/pi-models.json` — `models.json` для VM, где вместо ключей ссылки `$BOX_PI_<ПРОВАЙДЕР>_KEY`. Внутри VM переменная содержит заглушку, настоящий ключ подставляется на выходе и только для хоста провайдера (`Authorization`, для anthropic-совместимых ещё `x-api-key`);
- пишет `~/.config/box/pi-settings.json` — `settings.json` pi для VM: настройки образа, модель по умолчанию, уровень thinking и список Ctrl+P (`enabledModels`). Модели провайдеров, которых в VM нет, из списка убираются с предупреждением;
- проверяет с этого компьютера, как VM дойдёт до хоста провайдера. Имя, которое знает только корпоративный DNS (`llmlite….corp.example.corp`), получает `dns: corp`. Если сертификат хоста не подтверждают публичные CA, цепочка CA, которой доверяет этот компьютер, ложится в `~/.config/box/pi-<провайдер>-ca.pem` и становится `upstream_ca` сервиса;
- пишет `~/.config/box/box.d/pi-providers.yaml`: сервис `pi-<провайдер>` (хост в allowlist и DNS, секрет в Keychain), `providers` и `files` агента pi. Эти сервисы доступны **только pi**, другим агентам они не добавляются;
- обновляет DNS-резолвер: новый хост должен резолвиться до следующей сессии.

Ограничения:

- переносятся только провайдеры с `https` и именем хоста в `baseUrl`; `localhost`, IP и `http` пропускаются с предупреждением, как и хост, имени которого не знает ни публичный, ни корпоративный DNS;
- встроенные провайдеры pi (`deepseek`, `openai`… — без `baseUrl`, с ключом в `auth.json` pi) не переносятся. Нужен такой в VM — опиши его в `models.json` с `baseUrl` и `apiKey`;
- `headers` из `models.json` не переносятся (в них бывают ключи); `apiKey` как `!команда` в VM не выполнить: простой `!cat <файл>` читается только при `--store-keys`, остальное — `box login pi-<провайдер>`;
- `box` откажется запускать VM, если в `models.json` для VM (`agents.pi.files`) лежит настоящий ключ или `!команда` (проверка при каждом старте);
- повторный `box pi import` перезаписывает сгенерированные файлы, кроме выбора модели.

## Как агент узнаёт о среде

При старте VM хук `box-services` дописывает в файлы инструкций агента (`agents.<имя>.instructions`:
`~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, `~/.pi/agent/AGENTS.md` или твой `--instructions`)
блок между `<!-- box:services:begin -->` и `<!-- box:services:end -->`:

- **Environment:** имя режима и что его `mount` (`BOX_MOUNT`) значит для рабочей папки (ro; rw, но `.git` только чтение; none — ничего не смонтировано), правило «хосты не из списка заблокированы», в режиме с `read_only` — что сервисы только на чтение, какие программы есть в образе;
- **сервисы** с токенами: имя, хост, переменная, пример заголовка, описание;
- **инструменты** из `box tools`.

Существующий текст файла не трогается, повторный запуск заменяет блок. Копии: `~/.box/agent-notes.md`,
`~/.box/services.md`, `~/.box/services.json`. Подробнее — в [сервисах](services.md#как-агент-узнаёт-о-сервисах).
