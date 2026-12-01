#!/usr/bin/env bash
# Установка box без прав администратора: всё в ~/.box, ~/.microsandbox и ~/.local/bin.
#   ./install.sh            из клона репозитория box (собирает box из исходников, нужен Go)
# macOS на Apple Silicon; Linux x86_64 и aarch64 с KVM — экспериментально (README, раздел Linux).
#   BOX_PROFILE=<dev|analyst> ./install.sh             профиль задан заранее; BOX_PROFILE= — без профиля
#   CORP_CA_FILE=/путь/к/ca.pem ./install.sh           корпоративный CA из файла, а не из Keychain
# Обновление потом: box upgrade (git fetch, перемотка ветки и снова этот скрипт).
#
# Что ставится:
#   microsandbox  (закреплённая версия и sha256, без curl | sh)   → ~/.microsandbox
#   CoreDNS       (закреплённая версия, проверка sha256)          → ~/.box/bin/coredns
#   box                                                            → ~/.box/bin, ссылка в ~/.local/bin
# Дальше — box setup: в терминале по шагам (кто вы: разработчик или аналитик; агенты и сервисы; токены),
# при box upgrade и без терминала — без вопросов, с прежним выбором (box setup --refresh):
#   профиль (роль и её сервисы, catalog/)                         → ~/.config/box/box.d/00-profile.yaml
#   корпоративный CA, если сервис профиля на него ссылается        → ~/.config/box/corp-ca.pem
#   DNS-резолвер для песочниц: LaunchAgent на macOS, systemd --user на Linux
#   образы выбранных агентов, если запущен Docker; остальные — при первом запуске агента
set -euo pipefail

SRC=$(cd "$(dirname "$0")" && pwd -P)
# Версии и sha256 microsandbox и CoreDNS — в одном файле, его же вшивает в себя box (box doctor
# сверяет по нему установленное). Архивы качаются напрямую с GitHub и ставятся только при
# совпадении sha256 (официальный установщик сверяет архив с checksums.sha256 из того же релиза —
# это защита от битых загрузок, но не от подмены). Новые версии: scripts/bump-deps.sh.
# shellcheck source=internal/deps/deps.lock
. "$SRC/internal/deps/deps.lock"
case "$(uname -s)/$(uname -m)" in
  Darwin/arm64) OS=darwin PLATFORM=darwin_arm64 MSB_BUNDLE=microsandbox-darwin-aarch64.tar.gz ;;
  Linux/x86_64) OS=linux PLATFORM=linux_amd64 MSB_BUNDLE=microsandbox-linux-x86_64.tar.gz ;;
  Linux/aarch64 | Linux/arm64) OS=linux PLATFORM=linux_arm64 MSB_BUNDLE=microsandbox-linux-aarch64.tar.gz ;;
  *)
    printf 'install: нужен macOS на Apple Silicon или Linux x86_64/aarch64\n' >&2; exit 1 ;;
esac
# pin ИМЯ — значение для этой платформы: ИМЯ_<платформа> из deps.lock. Пустое значение — не
# «не совпала контрольная сумма», а отсутствующий пин: об этом и сообщение.
pin() {
  local name=$1_$PLATFORM v
  v=${!name:-}
  [ -n "$v" ] || { printf 'install: в internal/deps/deps.lock нет %s (платформа %s не закреплена)\n' "$name" "$PLATFORM" >&2; exit 1; }
  printf '%s' "$v"
}
MSB_TARBALL_SHA256=$(pin MSB_TARBALL_SHA256)
MSB_BIN_SHA256=$(pin MSB_BIN_SHA256)
LIBKRUNFW=$(pin MSB_LIBKRUNFW)
MSB_LIBKRUNFW_SHA256=$(pin MSB_LIBKRUNFW_SHA256)
COREDNS_SHA256=$(pin COREDNS_SHA256)
COREDNS_TGZ=coredns_${COREDNS_VERSION}_$PLATFORM.tgz

BOX_HOME=$HOME/.box
BIN=$BOX_HOME/bin

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }
die() { printf 'install: %s\n' "$*" >&2; exit 1; }
# Шаги, которые не останавливают установку (настройка: профиль, резолвер, образы), но без
# которых box работает не полностью: в конце — «установлено с ошибками» и код 1.
# Массивы раскрываются через ${A[@]+…}: пустой массив под set -u в bash 3.2 (macOS) — ошибка.
errors=()
failed() { errors+=("$1"); printf '    \033[31m%s\033[0m\n' "$1" >&2; }
# Временные папки всех шагов удаляет одна ловушка: вторая trap … EXIT заменила бы первую.
tmps=()
cleanup() { [ ${#tmps[@]} -eq 0 ] || rm -rf "${tmps[@]}"; }
trap cleanup EXIT
newtmp() { tmp=$(mktemp -d) && tmps+=("$tmp"); }

command -v go >/dev/null || die "нужен Go для сборки box: https://go.dev/dl/"
if [ "$OS" = darwin ]; then
  # box работает с Keychain через cgo, нужен компилятор C. CGO_ENABLED=1 при сборке: без cgo box соберётся,
  # но без Keychain.
  xcode-select -p >/dev/null 2>&1 || die "нужны Xcode Command Line Tools для сборки box: xcode-select --install"
else
    # box собирается с CGO_ENABLED=1: без компилятора C go build падает с невнятной ошибкой.
    command -v cc >/dev/null || command -v gcc >/dev/null \
      || die "нужен компилятор C (cc или gcc) для сборки box: apt install gcc libc6-dev (Debian, Ubuntu) или dnf install gcc (Fedora)"
    # microsandbox на Linux — это KVM; без /dev/kvm VM не стартует.
    [ -e /dev/kvm ] || die "нет /dev/kvm: нужен Linux с KVM (на облачной VM — с вложенной виртуализацией)"
    [ -r /dev/kvm ] && [ -w /dev/kvm ] \
      || echo '    нет доступа к /dev/kvm: sudo usermod -aG kvm $USER и войдите заново (продолжаю установку)'
    getconf GNU_LIBC_VERSION >/dev/null 2>&1 || die "microsandbox для Linux собран под glibc (2.28+), а здесь его нет"
    # Токены box хранит в Secret Service через secret-tool (README, раздел Linux).
    command -v secret-tool >/dev/null \
      || echo "    нет secret-tool: без него box login не сохранит токен. Поставьте libsecret-tools (Debian, Ubuntu) или libsecret (Fedora)"
fi
mkdir -p "$BIN" "$HOME/.local/bin" "$HOME/.config/box"

say "microsandbox $MSB_VERSION"
MSB_HOME=${MSB_HOME:-$HOME/.microsandbox}
# shasum есть на macOS, на Linux его может не быть (perl), sha256sum есть в coreutils.
if command -v sha256sum >/dev/null; then
  sha() { sha256sum "$1" 2>/dev/null | cut -d' ' -f1; }
else
  sha() { shasum -a 256 "$1" 2>/dev/null | cut -d' ' -f1; }
fi
if [ "$(sha "$MSB_HOME/bin/msb")" = "$MSB_BIN_SHA256" ] && [ "$(sha "$MSB_HOME/lib/$LIBKRUNFW")" = "$MSB_LIBKRUNFW_SHA256" ]; then
  echo "    уже установлен, sha256 совпал"
else
  newtmp
  curl -fsSL -o "$tmp/$MSB_BUNDLE" "https://github.com/superradcompany/microsandbox/releases/download/v$MSB_VERSION/$MSB_BUNDLE"
  [ "$(sha "$tmp/$MSB_BUNDLE")" = "$MSB_TARBALL_SHA256" ] || die "контрольная сумма архива microsandbox не совпала"
  tar -xzf "$tmp/$MSB_BUNDLE" -C "$tmp" msb "$LIBKRUNFW"
  [ "$(sha "$tmp/msb")" = "$MSB_BIN_SHA256" ] && [ "$(sha "$tmp/$LIBKRUNFW")" = "$MSB_LIBKRUNFW_SHA256" ] \
    || die "контрольные суммы msb/libkrunfw в архиве не совпали"
  mkdir -p "$MSB_HOME/bin" "$MSB_HOME/lib"
  install -m 755 "$tmp/msb" "$MSB_HOME/bin/msb"
  ln -sf msb "$MSB_HOME/bin/microsandbox"
  if [ "$OS" = darwin ]; then
    # Свежий inode: macOS кэширует подпись на vnode, перезапись запущенной библиотеки на месте ломает её.
    cp "$tmp/$LIBKRUNFW" "$MSB_HOME/lib/$LIBKRUNFW.tmp" && mv "$MSB_HOME/lib/$LIBKRUNFW.tmp" "$MSB_HOME/lib/$LIBKRUNFW"
    ln -sf "$LIBKRUNFW" "$MSB_HOME/lib/libkrunfw.dylib"
  else
    # Как официальный установщик: libkrunfw.so → libkrunfw.so.<ABI> → libkrunfw.so.<версия>.
    abi=${LIBKRUNFW#libkrunfw.so.}; abi=${abi%%.*}
    install -m 644 "$tmp/$LIBKRUNFW" "$MSB_HOME/lib/$LIBKRUNFW"
    ln -sf "$LIBKRUNFW" "$MSB_HOME/lib/libkrunfw.so.$abi"
    ln -sf "libkrunfw.so.$abi" "$MSB_HOME/lib/libkrunfw.so"
  fi
fi
# Ссылки — при каждой установке: msb мог стоять и раньше, а ссылок в ~/.local/bin не быть.
ln -sf "$MSB_HOME/bin/msb" "$HOME/.local/bin/msb"
ln -sf "$MSB_HOME/bin/microsandbox" "$HOME/.local/bin/microsandbox"

say "CoreDNS $COREDNS_VERSION"
# Установлен ли тот же CoreDNS — по sha256, а не по строке версии: её напечатает любой бинарник.
# В архиве релиза хэш есть только у архива, поэтому хэш бинарника из проверенного архива
# записывается рядом при установке: «<sha256 архива> <sha256 бинарника>».
coredns_sum=$BIN/coredns.sha256
if [ -x "$BIN/coredns" ] && [ -s "$coredns_sum" ] \
  && [ "$(cat "$coredns_sum")" = "$COREDNS_SHA256 $(sha "$BIN/coredns")" ]; then
  echo "    уже установлен, sha256 совпал"
else
  newtmp
  curl -fsSL -o "$tmp/$COREDNS_TGZ" "https://github.com/coredns/coredns/releases/download/v$COREDNS_VERSION/$COREDNS_TGZ"
  [ "$(sha "$tmp/$COREDNS_TGZ")" = "$COREDNS_SHA256" ] || die "контрольная сумма CoreDNS не совпала"
  tar -xzf "$tmp/$COREDNS_TGZ" -C "$tmp" coredns
  install -m 0755 "$tmp/coredns" "$BIN/coredns"
  printf '%s %s\n' "$COREDNS_SHA256" "$(sha "$BIN/coredns")" > "$coredns_sum"
fi

say "box"
(cd "$SRC" && CGO_ENABLED=1 go build -trimpath -ldflags "-X main.version=$(git -C "$SRC" describe --always --dirty 2>/dev/null || echo dev)" -o "$BIN/box" ./cmd/box)
# Откуда собран box: по этому файлу его находят box upgrade и box version.
[ -d "$BOX_HOME/state" ] || mkdir -m 700 "$BOX_HOME/state"
{
  echo "path=$SRC"
  echo "commit=$(git -C "$SRC" rev-parse HEAD 2>/dev/null || true)"
  echo "branch=$(git -C "$SRC" symbolic-ref -q --short HEAD 2>/dev/null || true)"
  echo "remote=$(git -C "$SRC" ls-remote --get-url 2>/dev/null || true)"
} > "$BOX_HOME/state/source"
ln -sf "$BIN/box" "$HOME/.local/bin/box"
case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) echo "    добавьте ~/.local/bin в PATH" ;; esac

# Без buildx Docker собирает старым builder'ом (DEPRECATED, его уберут): образы соберутся, но это ненадолго.
if command -v docker >/dev/null && docker info >/dev/null 2>&1 && ! docker buildx version >/dev/null 2>&1; then
  echo "    docker buildx не найден: старый builder Docker объявлен устаревшим."
  if [ "$OS" = darwin ]; then
    echo "    brew install docker-buildx (+ cliPluginsExtraDirs в ~/.docker/config.json, brew напишет как)"
  else
    echo "    поставьте пакет docker-buildx-plugin (Debian, Ubuntu, Fedora)"
  fi
fi

# Профиль, CA, DNS-резолвер и образы ставит box setup. В терминале он спрашивает: кто вы
# (профиль), с чем работаете, токены. При box upgrade (BOX_UPGRADE) и без терминала
# (cron) спросить некого: прежний профиль с теми же сервисами.
setup_args=()
[ -z "${BOX_PROFILE+set}" ] || setup_args+=(--profile "$BOX_PROFILE")
if [ -t 0 ] && [ -z "${BOX_UPGRADE:-}" ]; then
  "$BIN/box" setup ${setup_args[@]+"${setup_args[@]}"} \
    || failed "настройка не закончена (ошибка выше); продолжить: box setup"
else
  say "настройки (прежний выбор)"
  "$BIN/box" setup --refresh ${setup_args[@]+"${setup_args[@]}"} \
    || failed "настройки не обновлены (ошибка выше); повторить: box setup --refresh"
fi

if [ ${#errors[@]} -gt 0 ]; then
  printf '\nbox установлен с ошибками:\n' >&2
  printf '  - %s\n' "${errors[@]}" >&2
  exit 1
fi

[ -t 0 ] && [ -z "${BOX_UPGRADE:-}" ] || printf '\nГотово. Изменить выбор (агенты, сервисы, токены): box setup\n'
