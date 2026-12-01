#!/usr/bin/env bash
# Локальная проверка формулы Homebrew без публикации: собрать архив из рабочего
# дерева, сгенерировать формулу, поставить её из временного tap и (по желанию) убрать.
#
#   scripts/brew-local.sh install     поставить box через brew из текущего дерева
#   scripts/brew-local.sh uninstall   снять и убрать tap
#
# Зачем: install.sh ставит box в ~/.box и состояние в ~/.box; brew — в свой префикс
# и состояние в <prefix>/var/box. Это две параллельные установки с общим
# ~/.config/box и общим Keychain: удобно проверить формулу, не трогая рабочую.
#
# Чего НЕ делать с brew-версией, пока рабочая стоит из install.sh: не запускать
# `box setup` — он перепишет LaunchAgent резолвера на <prefix>/var/box/bin/coredns,
# и после `brew uninstall` резолвер останется без бинарника. Профиль, токены и
# сессии у двух установок тоже разные (общий только ~/.config/box).
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd -P)
tap=viartemev/local
version=$(git -C "$root" describe --always --dirty 2>/dev/null || echo dev)
work=$(mktemp -d)
src="box-$version"

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }
die() { printf 'brew-local: %s\n' "$*" >&2; exit 1; }

command -v brew >/dev/null || die "нужен brew"
command -v ruby >/dev/null || die "нужен ruby (для проверки формулы)"

case "${1:-}" in
install) ;;
uninstall)
  brew uninstall box 2>/dev/null || echo "box не установлен через brew"
  brew untap "$tap" 2>/dev/null || true
  prefix=$(brew --prefix)
  if [ -d "$prefix/var/box" ]; then rm -r "$prefix/var/box"; echo "убрано $prefix/var/box"; fi
  echo "готово: осталась установка из install.sh, если она была"
  exit 0
  ;;
*) die "использование: scripts/brew-local.sh install|uninstall" ;;
esac

# 1. Архив исходников из рабочего дерева: формула ставит из tarball, как из тега.
say "архив $src"
mkdir -p "$work/$src"
(cd "$root" && rsync -a --exclude .git --exclude .claude --exclude bin ./ "$work/$src/")
tar -czf "$work/$src.tar.gz" -C "$work" "$src"
sha=$(shasum -a 256 "$work/$src.tar.gz" | cut -d' ' -f1)

# 2. Формула: пины microsandbox и CoreDNS берутся из deps.lock, как у релиза;
# меняется только адрес архива — на локальный файл.
say "формула"
bash "$root/scripts/formula.sh" "$version" "$sha" "${BOX_REPO:-viartemev/box}" \
  | sed "s|https://github.com/[^\"]*/archive/refs/tags/v$version.tar.gz|file://$work/$src.tar.gz|" > "$work/box.rb"
ruby -c "$work/box.rb" >/dev/null || die "формула не разбирается ruby"
grep -q "file://$work/$src.tar.gz" "$work/box.rb" || die "в формуле остался не локальный url"

# 3. Временный tap и установка из исходников.
say "tap $tap"
brew tap-new "$tap" >/dev/null 2>&1 || true
tapdir=$(brew --repository "$tap")
mkdir -p "$tapdir/Formula"
cp "$work/box.rb" "$tapdir/Formula/box.rb"

if brew list --versions box >/dev/null 2>&1; then
  say "brew reinstall --build-from-source $tap/box"
  brew reinstall --build-from-source "$tap/box"
else
  say "brew install --build-from-source $tap/box"
  brew install --build-from-source "$tap/box"
fi

prefix=$(brew --prefix)
say "проверка"
"$prefix/bin/box" version
ls -1 "$prefix/opt/box/libexec"

cat <<EOS

Поставлено: $prefix/bin/box (состояние — $prefix/var/box)
В PATH первым идёт ~/.local/bin/box, если он есть: рабочая установка не затронута.
Убрать: scripts/brew-local.sh uninstall
EOS
