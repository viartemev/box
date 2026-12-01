#!/bin/sh
# История агента между сессиями. box подключает том msb (свой у каждого проекта и агента)
# в BOX_STATE_DIR и перечисляет в BOX_STATE папки агента ~/… через «:» (agents.<имя>.state).
# Каждая папка становится симлинком в том: ~/.claude/projects → $BOX_STATE_DIR/.claude/projects.
# Без тома (box --fresh, task, bb, том занят другой сессией) переменных нет и хук ничего не делает.
# Пути проверил box: ~/… без .. и не вложены друг в друга. Корень тома отдал агенту box-entry.
# Хук идёт первым (00-): остальные хуки уже видят симлинки.
# Ошибка здесь не останавливает старт VM: сессия просто идёт без истории.
[ -n "${BOX_STATE:-}" ] && [ -n "${BOX_STATE_DIR:-}" ] && [ -d "$BOX_STATE_DIR" ] || exit 0
set -f
IFS=:
for rel in $BOX_STATE; do
  case "$rel" in \~/*) sub=${rel#\~/} ;; *) continue ;; esac
  link="$HOME/$sub"
  dst="$BOX_STATE_DIR/$sub"
  if ! mkdir -p "$dst" "$(dirname "$link")"; then
    echo "box: история агента: не создать $dst" >&2
    continue
  fi
  if [ -L "$link" ]; then
    rm -f "$link"
  elif [ -d "$link" ]; then
    # Папка из образа: её файлы переносятся в том, но не затирают уже сохранённые.
    # Код выхода cp -n не смотрим: в разных версиях coreutils пропуск файла — ошибка или нет.
    cp -a -n "$link/." "$dst/" 2>/dev/null
    rm -rf "$link" || { echo "box: история агента: не убрать $link" >&2; continue; }
  elif [ -e "$link" ]; then
    echo "box: история агента: $link — не папка, оставляю как есть" >&2
    continue
  fi
  ln -s "$dst" "$link" || echo "box: история агента: не создать ссылку $link" >&2
done
exit 0
