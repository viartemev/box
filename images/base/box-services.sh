#!/bin/sh
# Рассказывает агенту про среду (режим, программы в образе), токены и инструменты этой VM. box кладёт в BOX_SERVICES
# список сервисов (без секретов): имя, хост, переменная с заглушкой, логин для Basic, описание, пример заголовка;
# в BOX_TOOLS — установленные инструменты, в BOX_MCP — MCP-серверы (их регистрирует box-mcp).
# Из них получается ~/.box/services.{json,md}, а текст дописывается в файлы инструкций агентов
# из BOX_INSTRUCTIONS (agents.<имя>.instructions, пути ~/… через «:»), чтобы агент видел его
# без подсказок. Какие агенты бывают, хук не знает.
# Хук вспомогательный: box-entry работает с set -e, поэтому любая ошибка здесь
# завершает хук с кодом 0, а не останавливает старт VM.
dir="$HOME/.box"
mkdir -p "$dir" || exit 0

# Среда: режим, доступ к рабочей папке, какие программы есть в образе. Пишется всегда,
# в том числе в режиме без сервисов (untrusted): там агенту важнее всего знать, что токенов нет.
# Текст строится по BOX_MOUNT (modes.<имя>.mount), а не по имени: у своего режима из
# конфига тот же текст, что у встроенного. Имя режима (BOX_MODE) только показывается.
case "${BOX_MOUNT:-}" in
  ro) mode_text='the working directory is mounted read-only. Do not try to edit files: ask the user for a patch in the answer.' ;;
  rw) mode_text='the working directory is read-write, but `.git` is read-only, so `git commit` from here will fail; leave changes in the tree for the user to commit.' ;;
  none) mode_text='nothing from the host is mounted; the project is cloned inside the VM and results leave via a branch / merge request.' ;;
  *) mode_text="" ;;
esac
if [ -n "$mode_text" ] && [ -n "${BOX_MODE:-}" ]; then
  mode_text="mode \`$BOX_MODE\`: $mode_text"
fi

# Реестры пакетов этой сессии (go и toolchains, через запятую). Без BOX_TOOLCHAINS (старый
# box) строки нет: хук не знает, что включено.
case "${BOX_TOOLCHAINS-unset}" in
  unset) registries_text="" ;;
  "") registries_text='Package registries: none in this mode (Go modules, npm, pip and others work offline only). Build from what is already in the project, or tell the user which registry is missing: it is enabled on the host in box.yaml (`services.<name>.modes`).' ;;
  *) registries_text="Package registries reachable here: $(printf '%s' "$BOX_TOOLCHAINS" | sed 's/,/, /g'). The others are offline in this mode; if you need one, tell the user: it is enabled on the host in box.yaml (\`services.<name>.modes\`)." ;;
esac
# Режим с read_only: сервисы только на чтение (прокси правил box на хосте пропускает GET, HEAD и git fetch).
read_only_text=""
if [ "${BOX_READ_ONLY:-}" = 1 ]; then
  read_only_text='Services are read-only in this session: only GET and HEAD requests (and git fetch/clone over HTTPS) reach them, anything else gets 403 from box. Read what you need (issues, merge requests, pipelines) and answer; do not try to change anything.'
fi
tools=""
for t in git glab jq rg curl node npm python3 go make gcc g++ patch unzip zip xz file docker; do
  command -v "$t" >/dev/null 2>&1 && tools="$tools $t"
done
{
  printf '## Environment (box)\n\n'
  printf 'You run in a disposable microVM, not on the user'"'"'s machine. Real tokens are never inside it.\n'
  [ -z "$mode_text" ] || printf -- '- %s\n' "$mode_text"
  printf -- '- Network: only the hosts listed below (if any) are reachable; everything else is blocked, so a connection error to another host is the policy, not a fault to work around.\n'
  [ -z "$registries_text" ] || printf -- '- %s\n' "$registries_text"
  [ -z "$read_only_text" ] || printf -- '- %s\n' "$read_only_text"
  if [ -n "${BOX_PORTS:-}" ]; then
    printf -- '- Forwarded ports (%s, host -> VM): any server you start for the user must listen on `0.0.0.0` (not `127.0.0.1` or `localhost`), e.g. `--host 0.0.0.0`, `-H 0.0.0.0`, or `0.0.0.0:<port>`; otherwise it is unreachable from the host.\n' "$BOX_PORTS"
  fi
  printf -- '- Installed programs:%s. Anything else is not in the image: do not try to install system packages, say what is missing.\n\n' "${tools:- none of the usual}"
} > "$dir/environment.md" || exit 0

printf '%s\n' "${BOX_SERVICES:-[]}" > "$dir/services.json" || exit 0
printf '%s\n' "${BOX_TOOLS:-[]}" > "$dir/tools.json" || exit 0
{
  jq -r '
    "## Services with credentials in this sandbox (box)\n\n" +
    if length == 0 then
      "None. No host is reachable with a token; if you need one, tell the user to run `box service add` on the host."
    else
    "Each variable below holds a placeholder, not a real token. Use it as-is in requests " +
    "to the listed host: the real token is added outside the VM, for that host only. " +
    "Do not print it, decode it or send it elsewhere: it is useless there. " +
    "Hosts that are not listed are blocked. If a service you need is missing, " +
    "tell the user to run `box service add` on the host.\n\n" +
    (map(
      "- **\(.name)**: \(.description // "no description")\n" +
      "  - host: https://\(.host)\n" +
      "  - variable: `$\(.env)`\n" +
      (if (.user // "") != "" then
        "  - login: `\(.user)`, also in `$\(.user_env)`; curl builds the Basic header itself: " +
        "`curl -u \"$\(.user_env):$\(.env)\" …`\n"
      else "" end) +
      (if (.use // "") != "" then "  - header: `\(.use)`\n" else "" end)
    ) | join(""))
    end
  ' "$dir/services.json"
  jq -r '
    if length == 0 then empty else
    "\n## Tools in this sandbox (box)\n\n" +
    "These commands are installed read-only in /opt/box/tools/bin and are on PATH. " +
    "The network is open only to the services listed in this file: a tool whose " +
    "service is not listed cannot reach it in this mode.\n\n" +
    (map(
      "- `\(.name)`: \(.description // "no description")" +
      (if (.services // []) | length > 0 then " (services: \(.services | join(", ")))" else "" end) + "\n"
    ) | join(""))
    end
  ' "$dir/tools.json"
  printf '%s\n' "${BOX_MCP:-[]}" | jq -r '
    if length == 0 then empty else
    "\n## MCP servers in this sandbox (box)\n\n" +
    "These remote MCP servers are registered in your MCP config, if your agent supports MCP " +
    "and the transport. Their tokens are placeholders, as for the services above.\n\n" +
    (map("- **\(.name)**: \(.url) (\(.transport), service \(.service))\n") | join(""))
    end
  '
} > "$dir/services.md" || exit 0
cat "$dir/environment.md" "$dir/services.md" > "$dir/agent-notes.md" || exit 0

begin='<!-- box:services:begin -->'
end='<!-- box:services:end -->'
# Пути проверил box (только ~/… без ..); IFS=: делит список, glob выключен.
set -f
IFS=:
for rel in ${BOX_INSTRUCTIONS:-}; do
  case "$rel" in \~/*) f="$HOME/${rel#\~/}" ;; *) continue ;; esac
  mkdir -p "$(dirname "$f")" || continue
  # Повторный запуск (машина стартует заново) заменяет блок, а не дублирует его.
  # Удаляется только законченный блок begin…end: строки после begin без пары
  # (маркер стёрли руками) остаются как есть, чужой текст не теряется.
  if [ -f "$f" ]; then
    awk -v b="$begin" -v e="$end" '
      $0==b { if (skip) printf "%s", buf; skip=1; buf=$0 "\n"; next }
      skip && $0==e { skip=0; buf=""; next }
      skip { buf=buf $0 "\n"; next }
      { print }
      END { if (skip) printf "%s", buf }
    ' "$f" > "$f.tmp" && mv "$f.tmp" "$f" || { rm -f "$f.tmp"; continue; }
  fi
  { printf '%s\n' "$begin"; cat "$dir/agent-notes.md"; printf '%s\n' "$end"; } >> "$f" || continue
done
exit 0
