# Машины

## Суть

Машина — долгоживущая microVM, которой управляет внешний плагин через `box machine up|exec|stop|rm|ls`.
`box` ничего не знает о том, кто её вызывает: он даёт VM с защитами (allowlist сети, подмена токенов,
правила allow/deny) и образ с агентами. Сейчас единственный плагин — [box-bb](https://github.com/viartemev/box-bb)
для [bb](https://github.com/get-bb/bb): на каждый тред своя microVM, в ней демон bb и агенты
Claude Code, Codex и pi. Проект клонируется в VM, с Mac ничего не монтируется. Проверено на
изолированном сервере bb с фейковым токеном.

## Быстро

```sh
box images build --machine    # собрать образ машин (из образов агентов machine.agents)
box machine ls                # машины
```

Руками `box machine up|exec|stop|rm|ls` обычно не нужны — их вызывает плагин.

## Как устроено

На каждый тред bb поднимается VM из образа `box-machine`, в ней работают демон bb и агенты образа
(`machine.agents`: Claude Code, Codex, pi).

- **Агента на тред выбирает bb,** а не `box`: агент по умолчанию и вопрос при первом запуске машин не касаются.
- **В машину попадают LLM только агентов образа,** у которых есть вход; про остальных `box machine up` предупреждает.
- **Ключи агентов из `box agents add` в машину не уходят:** таких агентов нет в образе, а их LLM получили бы все агенты машины.
- **Образ `box-machine` собирается из образов агентов `machine.agents`,** поэтому в машину можно добавить и своего агента из `box agents add`: `box images build --machine` соберёт его образ до машины. Хэш списка `machine.agents` тоже помнится: после его правки `box machine up` напоминает про `box images build`, а `box doctor` показывает ошибку.
- **Сервер bb из VM недоступен:** его локальный API без авторизации и умеет запускать команды на Mac. VM ходит к bb только через фильтрующий прокси плагина на хосте.
- **Сеть машины** — режим `machine`: npm (демон bb ставится через npm), сервисы с `modes: [..., machine]` (в профиле dev это GitLab, Jira и Confluence) и LLM агентов образа. При нарушении запрос блокируется и пишется в лог. Правила `allow`/`deny` сервисов действуют и здесь, через общий прокси машин ([машины](policy-proxy.md#машины-bb)).
- **Токены машина получает при старте VM.** `box machine stop` и затем `box machine up` запускают её снова со свежими токенами; плагин делает так, когда bb приостанавливает и возобновляет машину (`bb machine suspend`, `bb machine resume`).

Установка и работа — в [README box-bb](https://github.com/viartemev/box-bb), устройство —
в [docs/architecture.md](https://github.com/viartemev/box-bb/-/blob/main/docs/architecture.md),
модель угроз и проверки — в [docs/security.md](https://github.com/viartemev/box-bb/-/blob/main/docs/security.md).

Открытые вопросы по токенам в машинах — в [плане](plan-machine-credentials.md).
