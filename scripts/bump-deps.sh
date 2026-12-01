#!/usr/bin/env bash
# Переписывает internal/deps/deps.lock: качает релизы microsandbox и CoreDNS для всех платформ
# и считает sha256 архивов и файлов внутри них.
#   scripts/bump-deps.sh                      пересчитать хэши закреплённых версий (проверка файла)
#   scripts/bump-deps.sh 0.8.1                новая версия microsandbox
#   scripts/bump-deps.sh 0.8.1 1.15.1         и CoreDNS
# Каждый архив сверяется с sha256, который публикует сам релиз (microsandbox: checksums.sha256,
# CoreDNS: <архив>.sha256): без этой сверки опечатка в имени ассета или битая загрузка стали бы
# пином. Хэши msb и libkrunfw считаются уже по распакованному архиву — их публикует только он.
# Дальше: посмотрите дифф и — для microsandbox обязательно — прогоните ./selftest.sh
# (подмена токенов — код msb).
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd -P)
lock=$root/internal/deps/deps.lock
# shellcheck source=../internal/deps/deps.lock
. "$lock"
msb=${1:-$MSB_VERSION}
coredns=${2:-$COREDNS_VERSION}

if command -v sha256sum >/dev/null; then
  sha() { sha256sum "$1" | cut -d' ' -f1; }
else
  sha() { shasum -a 256 "$1" | cut -d' ' -f1; }
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# fetch <адрес> <файл> <что>: без -C, докачка битого файла дала бы хэш, не равный релизному.
# --retry берёт таймауты, 5xx и 429; битый адрес (404) им не повторяется.
fetch() {
  curl -fsSL --retry 5 -o "$2" "$1" \
    || { echo "bump: не скачалось ($3): $1" >&2; exit 1; }
}
# verify <файл> <sha256 из релиза> <что>: расхождение — это не «плохая загрузка» по умолчанию,
# а повод посмотреть, тот ли ассет и тот ли релиз.
verify() {
  local got; got=$(sha "$1")
  [ -n "$2" ] || { echo "bump: в релизе нет sha256 для $3" >&2; exit 1; }
  [ "$got" = "$2" ] || { echo "bump: $3 не совпал с sha256 релиза: скачано $got, в релизе $2" >&2; exit 1; }
}
# published <файл sha256> <имя ассета>: хэш ассета из файла, который публикует релиз.
published() {
  local want name
  want=$(awk -v a="$2" '$2 == a || NF == 1 { print $1; exit }' "$1")
  name=$(awk -v a="$2" '$2 == a { print $2; exit }' "$1")
  [ -z "$name" ] || [ "$name" = "$2" ] || { echo "bump: $1 описывает $name, а не $2" >&2; exit 1; }
  printf '%s' "$want"
}

out=$tmp/deps.lock
grep '^#' "$lock" > "$out"
printf 'MSB_VERSION=%s\nCOREDNS_VERSION=%s\n' "$msb" "$coredns" >> "$out"
fetch "https://github.com/superradcompany/microsandbox/releases/download/v$msb/checksums.sha256" "$tmp/msb.sha256" "microsandbox $msb checksums"
# платформа в lock : имя в релизе microsandbox : имя в релизе CoreDNS
for p in darwin_arm64:darwin-aarch64:darwin_arm64 linux_amd64:linux-x86_64:linux_amd64 linux_arm64:linux-aarch64:linux_arm64; do
  IFS=: read -r key msb_name coredns_name <<< "$p"
  echo "==> $key" >&2
  dir=$tmp/$key
  mkdir "$dir"

  msb_asset=microsandbox-$msb_name.tar.gz
  fetch "https://github.com/superradcompany/microsandbox/releases/download/v$msb/$msb_asset" "$dir/msb.tar.gz" "$msb_asset"
  verify "$dir/msb.tar.gz" "$(published "$tmp/msb.sha256" "$msb_asset")" "$msb_asset"
  # Библиотека с полной версией в имени, а не ссылки на неё (libkrunfw.dylib, libkrunfw.so.5).
  lib=$(tar -tzf "$dir/msb.tar.gz" | sed 's|^\./||' | grep -E '^libkrunfw\.(so\.[0-9]+\.[0-9]+\.[0-9]+|[0-9]+\.dylib)$')
  [ "$(printf '%s\n' "$lib" | wc -l)" -eq 1 ] || { echo "bump: в архиве $key не одна libkrunfw: $lib" >&2; exit 1; }
  tar -xzf "$dir/msb.tar.gz" -C "$dir" msb "$lib"

  coredns_asset=coredns_${coredns}_$coredns_name.tgz
  fetch "https://github.com/coredns/coredns/releases/download/v$coredns/$coredns_asset" "$dir/coredns.tgz" "$coredns_asset"
  fetch "https://github.com/coredns/coredns/releases/download/v$coredns/$coredns_asset.sha256" "$dir/coredns.sha256" "$coredns_asset.sha256"
  verify "$dir/coredns.tgz" "$(published "$dir/coredns.sha256" "$coredns_asset")" "$coredns_asset"

  {
    printf 'MSB_TARBALL_SHA256_%s=%s\n' "$key" "$(sha "$dir/msb.tar.gz")"
    printf 'MSB_BIN_SHA256_%s=%s\n' "$key" "$(sha "$dir/msb")"
    printf 'MSB_LIBKRUNFW_%s=%s\n' "$key" "$lib"
    printf 'MSB_LIBKRUNFW_SHA256_%s=%s\n' "$key" "$(sha "$dir/$lib")"
    printf 'COREDNS_SHA256_%s=%s\n' "$key" "$(sha "$dir/coredns.tgz")"
  } >> "$out"
done
cp "$out" "$lock"
git -C "$root" diff --stat -- "$lock" >&2
echo "готово: $lock (microsandbox $msb, CoreDNS $coredns). Дальше: go test ./internal/deps, ./install.sh, ./selftest.sh" >&2
