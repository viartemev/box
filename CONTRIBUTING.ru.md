# Как внести изменения в box

## Суть

`box` — инструмент безопасности, поэтому у изменений в нём чуть больше правил, чем обычно. Самое
важное — в разделе [Изменения в защите](#изменения-в-защите): принципы не нарушать, обязательные
флаги не делать опциональными, новые пути наружу описывать в модели угроз.

## Быстро

```sh
./install.sh                             # полная установка из клона: box, microsandbox, CoreDNS, образы
gofmt -l $(git ls-files '*.go')          # должно быть пусто
go vet ./... && go test -race ./...
box doctor && ./selftest.sh              # на Mac, если трогал защиту, сеть, монтирование или образы
```

Хотите добавить CLI-инструмент (gitleaks, yq, shellcheck…) — это одна запись в каталоге, без Go:
[docs/tools.md](docs/tools.md#добавить-инструмент-в-каталог-box-mr).

Ветка — `feat/…`, `fix/…`, `refactor/…` или `docs/…`. Коммит — `<область>: <что изменилось>` по-русски,
с маленькой буквы. Один MR — одно изменение, CI зелёный. Изменилось поведение для пользователя —
обнови `docs/` в том же MR.

## Что нужно

- macOS на Apple Silicon — чтобы запускать `box` целиком. Тесты и линтеры работают и на Linux (так их гоняет CI).
- Go 1.26.
- Docker с buildx — для образов.
- [shellcheck](https://www.shellcheck.net/) — для shell-скриптов.
- `jq` и `git` — для тестов, которые запускают скрипты образа (хуки, `box-task`): без них такие тесты
  пропускаются, а в CI падают.

## Сборка и запуск

```sh
go build -o /tmp/box ./cmd/box     # быстрая сборка для проверки
/tmp/box doctor

./install.sh                       # полная установка из клона: box, microsandbox, CoreDNS, образы
```

`install.sh` вшивает версию из `git describe` и ставит `box` в `~/.box/bin`. Образы собираются из
исходников, вшитых в бинарник (`images/images.go`), поэтому после правки `images/` пересобери `box`, а
затем `box images build`.

## Проверки

То же, что в CI (`.gitlab-ci.yml`):

```sh
gofmt -l $(git ls-files '*.go')    # должно быть пусто
go vet ./...
go test -race ./...
go install honnef.co/go/tools/cmd/staticcheck@v0.8.2 && staticcheck ./...   # версии — как в .gitlab-ci.yml
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
export GOOS=darwin GOARCH=arm64 CGO_ENABLED=0           # код под macOS без cgo, как job go-darwin
go vet ./... && go build ./... && staticcheck ./...
unset GOOS GOARCH CGO_ENABLED
git ls-files | while IFS= read -r f; do case $f in *.sh) echo "$f" ;; *) if head -n1 "$f" | grep -qE '^#!.*[/ ](ba)?sh( |$)'; then echo "$f"; fi ;; esac; done \
  | xargs shellcheck -S warning                     # все shell-скрипты, как job shellcheck
hadolint images/base/Dockerfile images/claude/Dockerfile images/codex/Dockerfile images/pi/Dockerfile
```

Список скриптов для `shellcheck` в CI не ведётся руками: это `*.sh` и файлы с `#!…sh` в первой строке.

На Mac, если меняешь сеть, монтирование или образы, проверь ещё на живой VM:

```sh
box doctor
./selftest.sh                                        # подстановка, allowlist, DNS
CONF=Corefile.selftest ./dns/run.sh &                  # резолвер selftest на :5354
DNS=127.0.0.1:5354 RESOLVER=1 DOCKER=1 ./selftest.sh    # через резолвер и с Docker
```

`selftest.sh` можно гонять и в CI: job `selftest-macos` запускается по расписанию или кнопкой, если
в настройках CI/CD задан `MACOS_RUNNER_TAG` — тег своего macOS-раннера.

Две проверки зависимостей в CI: `deps-checksums` в каждом пайплайне сверяет закреплённые хэши
архивов с теми, что публикует сам релиз (качаются только списки хэшей, не архивы);
`deps-latest` по расписанию говорит, вышел ли патч в закреплённой линии — жёлтый job значит
«пора `scripts/bump-deps.sh` и `./selftest.sh`», новый минор он только печатает.

## Как устроен код

Карта пакетов и жизненный цикл сессии — в [docs/architecture.md](docs/architecture.md). Коротко:

| Где | Что |
| --- | --- |
| `cmd/box` | CLI: разбор команд, подготовка сессии, отчёты |
| `internal/sandbox` | сборка команды `msb` со всеми обязательными флагами |
| `internal/policy` | прокси правил по методу и пути (`allow`/`deny`, `read_only`) |
| `internal/config` | конфиг, значения по умолчанию, проверки |
| `internal/dns`, `internal/keychain`, `internal/gitlab`, `internal/auth`, `internal/codex` | резолвер, Keychain, ротация GitLab, драйверы входа |
| `images/` | образы и скрипты внутри VM |
| `catalog/` | профили для `box setup`, вшиты в бинарник: `company.yaml` (общая часть), `services/<имя>.yaml` (сервисы компании), `roles/<роль>.yaml` (роли) |

## Стиль

- **Комментарии в коде — по-английски,** сообщения пользователю и документация — по-русски.
- **Комментарий объясняет «почему»,** особенно если за строкой стоит проверка из спайка или найденная атака. Пример — `folderMounts` в `internal/sandbox/sandbox.go`.
- **Сообщение об ошибке говорит, что делать:** `нет секрета gitlab — box login gitlab`, а не просто `secret not found`.
- **Без новых зависимостей без нужды.** Сейчас внешняя зависимость одна — `gopkg.in/yaml.v3`.
- **Тесты рядом с кодом.** Внешние сервисы — через `httptest` (см. `internal/gitlab/*_test.go`), сборка команды `msb` — сравнением аргументов (см. `internal/sandbox/sandbox_test.go`).

## Ветки, коммиты и MR

Подробности к «Быстро»:

- Сообщение коммита: `<область>: <что изменилось>` по-русски, с маленькой буквы. Область — пакет или команда:

  ```
  gitlab: срок токена 7 дней, перевыпуск при идущих сессиях перед истечением
  task: без форка не пушить в основной проект
  images: Go в песочнице, GOPROXY и кеш сборки в дисковых томах
  ```

- Один MR — одно изменение. CI должен быть зелёным.
- Изменилось поведение для пользователя — обнови документацию в `docs/` в том же MR.

## Изменения в защите

Если MR трогает `internal/sandbox`, `internal/policy`, `internal/config`
(проверки), `internal/keychain`, `internal/gitlab`, `internal/auth`, `images/` или `install.sh`:

1. **Не нарушай принципы** из [архитектуры](docs/architecture.md#принципы). Если без этого никак — сначала решение в ADR.
2. **Обязательные флаги не становятся опциональными.** Allowlist, `--tls-intercept`, `headers=[…]` у каждого секрета, DNS через резолвер, `.git` только на чтение — безусловно. Тест должен падать, если флаг пропал.
3. **Новый путь из VM наружу** (хост, монтирование, переменная) — опиши в [модели угроз](docs/security.md), что он открывает.
4. **Проверь на живой VM** (`box doctor`, `./selftest.sh`) и напиши в MR, что проверено и как.
5. **Ревью MR, затрагивающего защиту, — обязательно.**

## Обновление закреплённых версий

| Что | Где | Как |
| --- | --- | --- |
| microsandbox | `internal/deps/deps.lock`: версия и три sha256 на каждую платформу (архив, `msb`, `libkrunfw`). Файл читают и `install.sh`, и `box` (он вшит в бинарник) | `scripts/bump-deps.sh <версия>` скачивает релиз для всех платформ, сверяет архивы с sha256 из самого релиза и переписывает файл; посмотри дифф, затем **обязательно** `./install.sh` и `./selftest.sh` с резолвером и Docker. Безопасность секретов зависит от microsandbox |
| CoreDNS | тот же `internal/deps/deps.lock`: версия и sha256 архива на каждую платформу | `scripts/bump-deps.sh <версия msb> <версия CoreDNS>` |
| Базовые образы | `images/*/Dockerfile`, `FROM …@sha256:` | `docker pull <тег> && docker inspect --format '{{index .RepoDigests 0}}' <тег>` |
| Claude Code, Codex, pi | `images/<агент>/Dockerfile`, `ARG` | версия пакета; затем `box images build` и сессия с агентом |
| Go | `images/base/Dockerfile` и `.gitlab-ci.yml` (образ `.go`, по digest) | одна версия в обоих местах |

## Документация

- **Каждый документ начинается с «Суть» и «Быстро»:** два-три абзаца о том, что это и когда нужно, затем команды. Детали — ниже по тексту или по ссылке в справочник.
- `README.md` — витрина: что это, быстрый старт, ссылки. Подробности — в `docs/`.
- `docs/` — по одному файлу на тему, индекс в [docs/README.md](docs/README.md).
- ADR — решения и проверки за ними. Решение изменилось — новая редакция ADR, а не тихая правка.
- Пиши коротко и конкретно: команда, что она делает, почему так. Абзацы — по одному-два предложения.

## Уязвимости

Не в публичный issue — см. [SECURITY.md](SECURITY.md).
