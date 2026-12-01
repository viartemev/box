# Каталог: свои сервисы и роли

Каталог — это данные, а не код: сервисы компании и роли, из которых `box setup` собирает профиль
человека. Встроенный каталог лежит в `catalog/` репозитория box; компания кладёт свой поверх него
и не форкает box.

## Как это работает

`box` читает два слоя в таком порядке:

1. встроенный — `catalog/` в бинарнике (`company.yaml`, `services/`, `roles/`);
2. каталог компании — `~/.config/box/catalog`.

Файл с тем же именем из верхнего слоя **заменяет** нижний, остальные добавляются. Роль может
ссылаться на сервисы обоих слоёв: своя роль `dev` может взять встроенный `github` и свой `jira`.

```sh
box catalog source git@gitlab.example.corp:infra/box-catalog.git   # поставить
box catalog update                                                 # обновить (git pull)
box profile                                                        # каталог: <URL>@<коммит>
box catalog none                                                   # вернуться к встроенному
```

`box catalog source` проверяет каталог **до** установки, а `box catalog --check <папка>` делает то же,
ничего не ставя: это гейт в CI репозитория каталога.

```
каталог-компании/
  company.yaml            # общая часть: свой DNS, свой CA
  services/gitlab.yaml    # файлы сервисов: поля как у services.<имя> в box.yaml
  services/jira.yaml
  services/grafana.yaml
  roles/dev.yaml          # роли: title, description, agents, services, config
  roles/analyst.yaml
```

Минимум — одна роль: без ролей каталог не примут.

## Свой сервис

Формат — как у `services.<имя>` в `box.yaml`, только в отдельном файле; имя сервиса — имя файла
(`a-z`, `0-9`, `-`). Jira компании:

```yaml
kind: jira     # отсюда box task --jira берёт задачу
host: track.example.org
description: "Jira: задачи и доски (REST API)"
dns: corp
secret: jira
env: JIRA_TOKEN
headers: [Authorization]
login_hint: "личный токен: Профиль → Personal Access Tokens → Create token"
token_url: https://track.example.org/secure/ViewProfile.jspa
verify: /rest/api/2/myself
modes: [box, task, machine]
```

Поля те же, что в [`services.md`](services.md), плюс важное для каталога: `dns: corp` требует
`config.dns.corp` в `company.yaml`, а `upstream_ca` — `corp_ca_domain` там же.

```yaml
# company.yaml: общая часть всех ролей этой компании
corp_ca_domain: example.org
config:
  dns:
    corp: [10.0.0.53]
```

`box setup` положит CA этого домена в `~/.config/box/corp-ca.pem` (из Keychain, если сертификата нет —
из цепочки GitLab). Ручной путь: `CORP_CA_FILE` и `CORP_CA_DOMAIN`.

## Своя роль

```yaml
title: Аналитик
description: "таблицы и отчёты: Jira, Confluence"
agents: [claude]
services: [jira, confluence]
config:
  services:
    pypi: {modes: [box]}
```

`agents` — агенты роли, первый становится агентом по умолчанию; `services` — отмеченные по
умолчанию из каталога; `config` — что роль меняет во встроенном конфиге, в формате `box.yaml`.
Роль `dev` показывается первой: это инструмент разработки.

## Что проверить в CI каталога

Каталог ломает `box setup` всем, кто его поставил, поэтому проверка дешёвая и обязательная:

```yaml
# .gitlab-ci.yml репозитория каталога
check:
  image: golang:1.26
  script:
    - git clone --depth 1 https://github.com/<owner>/box.git /tmp/box
    - cd /tmp/box && go build -o /usr/local/bin/box ./cmd/box
    - box catalog --check "$CI_PROJECT_DIR"
```

Проверка ловит: имя сервиса не по правилам, неизвестное поле (разбор строгий), роль без `title` или
`agents`, роль со ссылкой на несуществующий сервис, `dns: corp` без `config.dns.corp`.

## Чего в каталоге быть не должно

- **Токенов и паролей.** Каталог — про хосты и правила, секреты живут в Keychain.
- **Учётных данных в URL.** Хост с логином в строке попадёт в правила и в конфиг VM.
- **Внутренних имён в публичном каталоге.** Имена хостов и адреса DNS — карта сети: только в
  закрытом репозитории компании.
