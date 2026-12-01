#!/bin/sh
# Кладёт файлы конфигурации агента (agents.<имя>.files) из BOX_FILES: JSON-объект
# «путь ~/… → содержимое». Настоящих секретов в них нет: box проверяет это до старта VM
# (для models.json pi — ещё и что ключи только ссылки $NAME). Пути проверил box: ~/… без ..
[ -n "${BOX_FILES:-}" ] || exit 0
printf '%s' "$BOX_FILES" | jq -r 'keys[]' | while IFS= read -r rel; do
  case "$rel" in \~/*) f="$HOME/${rel#\~/}" ;; *) continue ;; esac
  mkdir -p "$(dirname "$f")" || exit 1
  printf '%s' "$BOX_FILES" | jq -j --arg k "$rel" '.[$k]' > "$f" || exit 1
  chmod 600 "$f"
done
