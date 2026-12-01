#!/bin/sh
# git-хосты сессии (BOX_GIT_HOSTS: host, env, user) из VM доступны только по HTTPS, а адрес
# проекта часто SSH (так его клонирует bb). Переписываем SSH-адреса на HTTPS: токен подставит
# credential helper box. Без BOX_GIT_HOSTS (box старее образа) — только GitLab из BOX_GITLAB_HOST.
#
# Go спрашивает у хоста, где лежит модуль (?go-get=1). Без авторизации GitLab не раскрывает
# путь проекта и для подгрупп отвечает неверно (берёт первые два сегмента). Go берёт логин
# из ~/.netrc; в нём только заглушки, настоящий токен подставит сетевой стек box.
# Хук вспомогательный: box-entry работает с set -e, поэтому хук всегда завершается с кодом 0.
hosts=${BOX_GIT_HOSTS:-}
if [ -z "$hosts" ]; then
  [ -n "${BOX_GITLAB_HOST:-}" ] || exit 0
  hosts=$(jq -nc --arg h "$BOX_GITLAB_HOST" '[{host: $h, env: "GITLAB_TOKEN", user: "oauth2"}]') || exit 0
fi
umask 077
netrc="$HOME/.netrc"
printf '%s' "$hosts" | jq -r '.[] | [.host, (.env // ""), (.user // "")] | join("|")' 2>/dev/null |
  while IFS='|' read -r host env user; do
    # Хост, переменную и логин проверил box; здесь — чтобы не испортить gitconfig и .netrc.
    case "$host" in '' | *[!a-z0-9.-]*) continue ;; esac
    git config --global --replace-all url."https://$host/".insteadOf "git@$host:"
    git config --global --add url."https://$host/".insteadOf "ssh://git@$host/"
    case "$env" in '' | *[!A-Za-z0-9_]*) continue ;; esac
    case "$user" in *[!A-Za-z0-9._@-]*) continue ;; esac
    token=$(printenv "$env") || continue
    [ -n "$token" ] || continue
    printf 'machine %s login %s password %s\n' "$host" "${user:-oauth2}" "$token"
  done > "$netrc.tmp" || { rm -f "$netrc.tmp"; exit 0; }
# Пустой файл не нужен: токенов нет — нет и .netrc, как раньше.
if [ -s "$netrc.tmp" ]; then
  chmod 600 "$netrc.tmp" && mv "$netrc.tmp" "$netrc"
else
  rm -f "$netrc.tmp"
fi
exit 0
