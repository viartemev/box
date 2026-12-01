#!/usr/bin/env bash
# Печатает формулу Homebrew для релиза box: пины microsandbox и CoreDNS берутся из
# internal/deps/deps.lock — того же файла, по которому ставит install.sh, поэтому
# формула и установщик не расходятся.
#
#   scripts/formula.sh <версия> <sha256 архива исходников> [репозиторий]
#   scripts/formula.sh 0.1.0 abc123… viartemev/box > packaging/homebrew/Formula/box.rb
#
# SHA берётся у архива исходников релиза: GitHub отдаёт его в ответе на
# https://github.com/<repo>/releases/download/v<версия>/… либо считает CI и кладёт
# в release-notes. Пустая версия или SHA — ошибка: формула без пина не годится.
set -euo pipefail
# Переменные MSB_* и COREDNS_* приходят из internal/deps/deps.lock через source;
# без -x shellcheck их не видит и считает неназначенными (SC2154).

root=$(cd "$(dirname "$0")/.." && pwd -P)
# shellcheck source=../internal/deps/deps.lock
. "$root/internal/deps/deps.lock"

# pin ИМЯ — значение из deps.lock по имени: косвенное раскрытие и проверка на месте,
# без прямых ссылок на переменные, которых shellcheck не видит без -x.
pin() {
  local v=${!1:-}
  [ -n "$v" ] || { echo "formula: в deps.lock нет $1" >&2; exit 1; }
  printf '%s' "$v"
}

version=${1:-}
source_sha=${2:-}
repo=${3:-viartemev/box}

[ -n "$version" ] || { echo "formula: нужна версия: scripts/formula.sh <версия> <sha256> [repo]" >&2; exit 1; }
[ -n "$source_sha" ] || { echo "formula: нужен sha256 архива исходников v$version" >&2; exit 1; }
case "$version" in v*) echo "formula: версия без v: $version" >&2; exit 1 ;; esac

# Платформа формулы: microsandbox работает в microVM через libkrun — на macOS это
# Apple Silicon. Linux ставится install.sh, у него свои пути и KVM.
msb_tarball_sha=$(pin MSB_TARBALL_SHA256_darwin_arm64)
msb_lib=$(pin MSB_LIBKRUNFW_darwin_arm64)
coredns_sha=$(pin COREDNS_SHA256_darwin_arm64)

cat <<EOF
# Сгенерировано scripts/formula.sh из internal/deps/deps.lock — не править руками.
# Обновление: scripts/formula.sh <версия> <sha256> > Formula/box.rb в репозитории tap.
class Box < Formula
  desc "Coding agents in a microVM without real tokens"
  homepage "https://github.com/$repo"
  url "https://github.com/$repo/archive/refs/tags/v$version.tar.gz"
  sha256 "$source_sha"
  license "MIT"
  version "$version"

  depends_on "go" => :build
  depends_on arch: :arm64 # microsandbox: microVM на libkrun, macOS Apple Silicon

  # microsandbox — сетевой стек VM и подмена заглушек на настоящие токены.
  resource "microsandbox" do
    url "https://github.com/superradcompany/microsandbox/releases/download/v$MSB_VERSION/microsandbox-darwin-aarch64.tar.gz"
    sha256 "$msb_tarball_sha"
  end

  # CoreDNS — резолвер песочниц: внутренние имена в корпоративный DNS, чужие в NXDOMAIN.
  resource "coredns" do
    url "https://github.com/coredns/coredns/releases/download/v$COREDNS_VERSION/coredns_${COREDNS_VERSION}_darwin_arm64.tgz"
    sha256 "$coredns_sha"
  end

  def install
    # libkrunfw рядом с msb: msb ищет библиотеку по своему каталогу.
    resource("microsandbox").stage do
      libexec.install "msb", "$msb_lib"
    end
    resource("coredns").stage { libexec.install "coredns" }

    # Состояние box — вне Cellar, как и положено: ~/.box остаётся у установки
    # через install.sh, а у brew — var/box под префиксом.
    (var/"box/bin").mkpath
    system "go", "build", "-trimpath", "-ldflags", "-s -w -X main.version=#{version}", "-o", libexec/"box-bin", "./cmd/box"
    # var/ переживает переустановку: старую ссылку убираем, иначе brew upgrade
    # падает на EEXIST.
    coredns = var/"box/bin/coredns"
    # var/ переживает установку: старая ссылка может висеть на снесённый keg.
    coredns.delete if coredns.symlink? || coredns.exist?
    coredns.make_relative_symlink(libexec/"coredns")
    # MSB_HOME не выставляется: microsandbox не работает из префикса, куда может
    # писать кто-то ещё ("catalog ancestor … permits path substitution"). msb и
    # libkrunfw лежат в libexec как источник, а box setup копирует их в ~/.microsandbox
    # (sandbox.EnsureMsb) — туда же, куда их ставит install.sh.
    (bin/"box").write_env_script libexec/"box-bin", BOX_HOME: var/"box"
  end

  def caveats
    <<~EOS
      Осталось настроить (роль, агенты, токены, резолвер :5353):

        box setup

      Свои сервисы и роли компании — каталогом поверх встроенного:

        box catalog source <URL git-репозитория>   # docs/catalog.md

      Обновление: brew upgrade box. Установка через install.sh и brew не мешают
      друг другу, но состояние у них разное: ~/.box и <prefix>/var/box.
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/box version")
  end
end
EOF
