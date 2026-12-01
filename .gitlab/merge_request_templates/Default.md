## Что и зачем

<!-- Что изменилось для пользователя и почему. Ссылка на issue, если есть. -->

## Как проверено

<!-- Тесты, box doctor, selftest.sh, сессия с агентом — что именно запускал. -->

## Чек-лист

- [ ] `gofmt`, `go vet`, `go test -race ./...` проходят
- [ ] новые shell-скрипты добавлены в `shellcheck` в `.gitlab-ci.yml`
- [ ] документация в `docs/` обновлена, если поведение изменилось

### Если MR трогает защиту

<!-- internal/sandbox, internal/config (проверки), internal/keychain, internal/gitlab, internal/auth, images/, install.sh -->

- [ ] принципы из `docs/architecture.md` не нарушены (или есть решение в ADR)
- [ ] обязательные флаги остаются безусловными, тест упадёт, если флаг пропадёт
- [ ] новый путь из VM наружу описан в `docs/security.md`
- [ ] проверено на живой VM: `box doctor`, `./selftest.sh`
