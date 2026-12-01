#!/bin/sh
# Регистрирует удалённые MCP-серверы (mcp: в конфиге box) в конфигах агентов. box кладёт в BOX_MCP
# серверы этой сессии: имя, url, transport, заголовок, слово перед токеном и переменную с заглушкой;
# в BOX_MCP_CONFIG — форматы конфигов агентов (agents.<имя>.mcp_config) через запятую. Каких
# агентов это касается, хук не знает. Настоящих токенов здесь нет: в конфиг попадает ссылка на
# переменную, токен подставит сетевой стек box на выходе, только для хоста сервиса (url — на нём).
# Повторный запуск (машина стартует заново) сначала убирает серверы прошлого запуска.
# Хук вспомогательный: ошибка здесь не останавливает старт VM.
[ -n "${BOX_MCP:-}" ] || exit 0
dir="$HOME/.box"
mkdir -p "$dir" || exit 0
prev="$dir/mcp.json"
[ -s "$prev" ] || printf '[]\n' > "$prev" || exit 0
servers="$dir/mcp.new.json"
printf '%s\n' "$BOX_MCP" > "$servers" || exit 0

# mcp_json <файл> <фильтр серверов> <запись сервера>: mcpServers в JSON-конфиге (Claude Code, pi),
# последние два — выражения jq. Остальной файл не трогается. "${VAR}" в заголовке оба агента
# раскрывают сами из окружения (Claude Code 2.1 и pi 1.5 проверены).
mcp_json() {
  f="$1"
  mkdir -p "$(dirname "$f")" || return 0
  [ -s "$f" ] || printf '{}\n' > "$f" || return 0
  jq --slurpfile prev "$prev" --slurpfile new "$servers" '
    def auth: if (.header // "") == "" then {} else
      {headers: {(.header): ((if (.scheme // "") != "" then .scheme + " " else "" end) + "${" + .env + "}")}} end;
    .mcpServers = ((.mcpServers // {}) | del(.[$prev[0][].name])) +
      ($new[0] | map(select('"$2"') | {key: .name, value: ('"$3"' + auth)}) | from_entries)
  ' "$f" > "$f.tmp" && mv "$f.tmp" "$f" || rm -f "$f.tmp"
}

# Codex: блок [mcp_servers.<имя>] между маркерами в config.toml; прошлый блок заменяется.
# Строки TOML — через tojson: экранирование JSON подходит и для TOML. SSE Codex не понимает.
mcp_toml() {
  f="$1"
  begin='# box:mcp:begin'
  end='# box:mcp:end'
  mkdir -p "$(dirname "$f")" || return 0
  touch "$f" || return 0
  awk -v b="$begin" -v e="$end" '
    $0==b { skip=1; next }
    skip && $0==e { skip=0; next }
    !skip { print }
  ' "$f" > "$f.tmp" || { rm -f "$f.tmp"; return 0; }
  {
    printf '%s\n' "$begin"
    jq -r '.[] | select(.transport == "http") |
      "[mcp_servers.\(.name | tojson)]\nurl = \(.url | tojson)\n" +
      if (.header // "") == "" then ""
      elif (.header | ascii_downcase) == "authorization" and .scheme == "Bearer" then
        "bearer_token_env_var = \(.env | tojson)\n"
      elif (.scheme // "") == "" then
        "env_http_headers = { \(.header | tojson) = \(.env | tojson) }\n"
      else
        # Другое слово перед токеном: Codex берёт из переменной только значение целиком,
        # поэтому пишется сама заглушка — она не секрет.
        "http_headers = { \(.header | tojson) = \("\(.scheme) \($ENV[.env] // "")" | tojson) }\n"
      end' "$servers"
    printf '%s\n' "$end"
  } >> "$f.tmp" && mv "$f.tmp" "$f" || rm -f "$f.tmp"
}

IFS=,
for format in ${BOX_MCP_CONFIG:-}; do
  case "$format" in
    claude-json) mcp_json "$HOME/.claude.json" 'true' '{type: .transport, url}' ;;
    pi-json) mcp_json "${PI_CODING_AGENT_DIR:-$HOME/.pi/agent}/mcp.json" '.transport == "http"' \
      '{url} + if (.description // "") != "" then {description} else {} end' ;;
    codex-toml) mcp_toml "${CODEX_HOME:-$HOME/.codex}/config.toml" ;;
  esac
done
mv "$servers" "$prev"
exit 0
