#!/usr/bin/env bash
# Ручной запуск split-резолвера на 127.0.0.1 — для selftest.sh. В работе резолвер
# ставит box setup: LaunchAgent dev.box.dns под вашим пользователем, Corefile из box.yaml.
#   ./dns/run.sh                                         # Corefile на :5353
#   CORP_DNS=10.0.0.1 PUBLIC_DNS=9.9.9.9 ./dns/run.sh
#   CONF=Corefile.selftest ./dns/run.sh                  # для selftest.sh: плюс httpbin.org, на :5354
#   PORT=5355 COREDNS=/opt/homebrew/bin/coredns ./dns/run.sh
# Порт selftest — 5354: 5353 обычно занят резолвером box (box setup).
# CoreDNS — COREDNS, иначе тот, что поставил install.sh (~/.box/bin/coredns), иначе ./bin/coredns,
# иначе coredns из PATH.
set -euo pipefail
cd "$(dirname "$0")"
export CORP_DNS=${CORP_DNS:-10.0.0.53}
export PUBLIC_DNS=${PUBLIC_DNS:-1.1.1.1}
CONF=${CONF:-Corefile}
if [ "$CONF" = Corefile.selftest ]; then
  PORT=${PORT:-5354}
else
  PORT=${PORT:-5353}
fi
if [ -z "${COREDNS:-}" ]; then
  for COREDNS in "$HOME/.box/bin/coredns" ./bin/coredns "$(command -v coredns || true)"; do
    [ ! -x "$COREDNS" ] || break
  done
fi
[ -x "$COREDNS" ] || { echo "dns/run.sh: нет CoreDNS ($COREDNS): ./install.sh или COREDNS=/путь/к/coredns" >&2; exit 1; }
exec "$COREDNS" -conf "$CONF" -dns.port "$PORT"
