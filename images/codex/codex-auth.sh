#!/bin/sh
# Собирает ~/.codex/auth.json из переменных box. Настоящих токенов здесь нет:
#   BOX_CODEX_ACCESS      заглушка access-токена (подставляется на выходе к chatgpt.com)
#   BOX_CODEX_ID_TOKEN    id-токен без подписи: только email, тариф, аккаунт
#   BOX_CODEX_ACCOUNT_ID  заголовок chatgpt-account-id
# last_refresh = момент старта VM. Без него Codex 0.169 считает вход устаревшим и вообще не добавляет
# Authorization к запросам (в запросах только chatgpt-account-id) — chatgpt.com отвечает 401. box обновляет
# access-токен на хосте минимум за сутки до истечения, поэтому на старте VM он свежий; Codex пытается
# обновить его сам только через 8 дней после last_refresh, а в VM refresh-токена нет (box-host-only).
# set -eu: без auth.json Codex не войдёт, и ошибка здесь должна остановить старт VM (box-entry
# прерывается на упавшем хуке), а не дать сессию с невалидным входом. box задаёт все три
# переменные вместе (internal/codex).
set -eu
[ -n "${BOX_CODEX_ACCESS:-}" ] || exit 0
mkdir -p "$HOME/.codex"
jq -n \
  --arg now "$(date -u +%Y-%m-%dT%H:%M:%S.000000Z)" \
  --arg id "$BOX_CODEX_ID_TOKEN" \
  --arg access "$BOX_CODEX_ACCESS" \
  --arg account "$BOX_CODEX_ACCOUNT_ID" \
  '{auth_mode: "chatgpt", OPENAI_API_KEY: null, last_refresh: $now,
    tokens: {id_token: $id, access_token: $access, refresh_token: "box-host-only", account_id: $account}}' \
  > "$HOME/.codex/auth.json"
chmod 600 "$HOME/.codex/auth.json"
