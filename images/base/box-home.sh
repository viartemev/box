#!/bin/sh
# Личный слой настроек. ~/.config/box/home/<агент>/ с хоста смонтирован только на чтение в
# BOX_HOME_LAYERS/<агент>; хук копирует его в $HOME. Это копия: агент может менять её у себя,
# но на хост это не уходит и в следующую сессию не переносится.
# JSON-файл, который уже есть в образе (~/.claude/settings.json, ~/.claude.json), сливается:
# ключи слоя поверх ключей образа, так настройки образа (без онбординга и запросов) не теряются.
# Остальные файлы заменяют файлы образа.
# Слой проверил box: только обычные файлы и папки, без симлинков и секретов сессии.
# Хук идёт до box-files (файлы из agents.<имя>.files главнее слоя) и box-services (блок про
# сервисы дописывается к CLAUDE.md из слоя, а не затирается им).
# Ошибка здесь не останавливает старт VM.
[ -n "${BOX_HOME_LAYERS:-}" ] && [ -d "$BOX_HOME_LAYERS" ] || exit 0
for layer in "$BOX_HOME_LAYERS"/*/; do
  [ -d "$layer" ] || continue
  (cd "$layer" && find . -mindepth 1 -type d) | while IFS= read -r d; do
    mkdir -p "$HOME/${d#./}" || echo "box: личный слой: не создать ~/${d#./}" >&2
  done
  (cd "$layer" && find . -type f) | while IFS= read -r f; do
    rel=${f#./}
    src="$layer$rel"
    dst="$HOME/$rel"
    case "$rel" in
      *.json)
        if [ -f "$dst" ] && merged=$(jq -s '.[0] * .[1]' "$dst" "$src" 2>/dev/null); then
          printf '%s\n' "$merged" > "$dst" || echo "box: личный слой: не записать ~/$rel" >&2
          continue
        fi ;;
    esac
    # Права — как у файла слоя, но с записью: копию агент вправе менять.
    cp "$src" "$dst" && chmod u+w "$dst" || echo "box: личный слой: не скопировать ~/$rel" >&2
  done
done
exit 0
