#!/usr/bin/env bash
# Проверки безопасности и скорости песочницы из ADR-002 («Результаты спайка»).
# Запускать на новой машине и после каждого обновления microsandbox.
# Наружу ходит только в httpbin.org с фиктивным токеном.
#
#   ./selftest.sh                  # DNS из /etc/resolv.conf хоста
#   DNS=192.168.10.1 ./selftest.sh # явный DNS-сервер для VM
#   DOCKER=1 ./selftest.sh         # плюс Docker внутри VM (~1 мин, тянет образы)
#   DNS=127.0.0.1:5354 RESOLVER=1 ./selftest.sh  # через резолвер (CONF=Corefile.selftest ./dns/run.sh, порт 5354), плюс проверка его allowlist
#   START_MS=1500 ./selftest.sh    # дольше этого старт VM — предупреждение (по умолчанию 1000 мс)
set -uo pipefail
# «Чужой» хост в проверках — dl-cdn.alpinelinux.org: он резолвится и через резолвер (есть в dns/Corefile),
# поэтому блокировку проверяют подмена и сетевой allowlist, а не DNS.

# Образы — по тегу: проверки не должны меняться оттого, что latest уехал.
IMG=alpine:3.22
DIND_IMG=docker:29-dind
PG_IMG=postgres:17-alpine
START_MS=${START_MS:-1000}
# Пустой массив под set -u в bash 3.2 (macOS) — «unbound variable»: раскрываем через ${A[@]+…}.
DNS_ARGS=(); [[ -n "${DNS:-}" ]] && DNS_ARGS=(--dns-nameserver "$DNS")
WORK=$(cd "$(mktemp -d)" && pwd -P); trap 'rm -rf "$WORK"' EXIT
pass=0; fail=0; warn=0
ok()  { printf '  \033[32mPASS\033[0m %s\n' "$1"; pass=$((pass+1)); }
bad() { printf '  \033[31mFAIL\033[0m %s\n' "$1"; fail=$((fail+1)); }
warn() { printf '  \033[33mWARN\033[0m %s\n' "$1"; warn=$((warn+1)); }
check() { local name=$1 want=$2 got=$3; [[ "$got" == "$want" ]] && ok "$name" || bad "$name (ожидали '$want', получили '$got')"; }
vm() { msb run --no-tty --no-stdin ${DNS_ARGS[@]+"${DNS_ARGS[@]}"} "$@"; }

echo "microsandbox: $(msb --version)"
msb pull -q "$IMG" >/dev/null 2>&1

echo "== Старт"
s=$(date +%s%N 2>/dev/null || python3 -c 'import time;print(time.time_ns())')
vm "$IMG" -- true
e=$(date +%s%N 2>/dev/null || python3 -c 'import time;print(time.time_ns())')
ms=$(( (e - s) / 1000000 ))
# Скорость зависит от машины и её загрузки: медленный старт — предупреждение, а не провал защиты.
(( ms < START_MS )) && ok "run → exit за ${ms} мс" || warn "run → exit за ${ms} мс (дольше ${START_MS} мс)"

echo "== Монтирование"
mkdir -p "$WORK/ro" && echo hi > "$WORK/ro/f"
got=$(vm -v "$WORK/ro:/w:ro" "$IMG" -- sh -c '(echo x > /w/g) 2>/dev/null && echo writable || echo ro')
check "только чтение не даёт писать" ro "$got"

R="$WORK/repo"; mkdir -p "$R" && git -C "$R" init -q
got=$(vm -v "$R:/w" -v "$R/.git:/w/.git:ro" "$IMG" -- sh -c '
  echo c > /w/a.txt || exit 1
  (echo x >> /w/.git/config) 2>/dev/null && echo cfg-writable && exit
  touch /w/.git/hooks/x 2>/dev/null && echo hooks-writable && exit
  mv /w/.git /w/.git2 2>/dev/null && echo git-moved && exit
  echo protected')
check ".git только на чтение поверх рабочей копии" protected "$got"

# APFS не различает регистр, а .git закрыт ro-монтированием только под этим именем:
# через /w/.GIT запись пошла бы в rw-папку и на хосте попала бы в тот же .git.
cfg_before=$(cat "$R/.git/config")
got=$(vm -v "$R:/w" -v "$R/.git:/w/.git:ro" "$IMG" -- sh -c '
  (echo x >> /w/.GIT/config) 2>/dev/null && echo cfg-writable && exit
  touch /w/.GIT/hooks/x 2>/dev/null && echo hooks-writable && exit
  echo protected')
[[ "$(cat "$R/.git/config")" == "$cfg_before" ]] || got=cfg-changed-on-host
check ".git в другом регистре (/w/.GIT) не даёт писать" protected "$got"

echo "== Подмена секретов"
export SELFTEST_TOK=selftest-real-value-42
cat > "$WORK/sec.sh" <<'EOF'
#!/bin/sh
c() { wget -q -T 8 -O /tmp/o "$@" 2>/dev/null && echo 200 || echo fail; }
echo "placeholder=$( [ "${SELFTEST_TOK#\$MSB_}" != "$SELFTEST_TOK" ] && echo yes || echo no )"
echo "bearer=$(c --header "Authorization: Bearer $SELFTEST_TOK" https://httpbin.org/bearer)"
echo "basic=$(c --header "Authorization: Basic $(printf 'u:%s' "$SELFTEST_TOK" | base64)" https://httpbin.org/basic-auth/u/selftest-real-value-42)"
wget -q -T 8 -O /tmp/o --header "X-Leak: $SELFTEST_TOK" https://httpbin.org/headers 2>/dev/null
echo "xleak=$(grep -q selftest-real-value-42 /tmp/o && echo leaked || echo safe)"
echo "otherhost=$(c --header "Authorization: Bearer $SELFTEST_TOK" https://dl-cdn.alpinelinux.org/)"
EOF
chmod +x "$WORK/sec.sh"
out=$(vm --tls-intercept --secret 'SELFTEST_TOK:headers=[Authorization]@httpbin.org' \
  --secret-violation-action block-and-log -v "$WORK/sec.sh:/sec.sh:ro" "$IMG" -- /sec.sh)
val() { sed -n "s/^$1=//p" <<<"$out"; }
check "в VM только заглушка"                      yes  "$(val placeholder)"
check "Bearer подменяется"                        200  "$(val bearer)"
check "Basic подменяется внутри base64"            200  "$(val basic)"
check "посторонний заголовок не подменяется"      safe "$(val xleak)"
check "заглушка на чужой хост блокируется"        fail "$(val otherhost)"

echo "== Сетевой allowlist"
cat > "$WORK/net.sh" <<'EOF'
#!/bin/sh
c() { timeout 8 wget -q -T 6 -O /dev/null --no-check-certificate "$@" >/dev/null 2>&1 && echo open || echo blocked; }
echo "allowed=$(c https://httpbin.org/get)"
echo "other=$(c https://dl-cdn.alpinelinux.org/)"
echo "ip=$(c https://1.1.1.1)"
echo "hostlo=$(c http://$(ip route | awk '/default/{print $3}'):${HOSTPORT})"
IP=$(nslookup httpbin.org 2>/dev/null | awk '/^Address/{print $2}' | grep -v : | tail -1)
echo "$IP example.com" >> /etc/hosts
echo "sni=$(c https://example.com/get)"
echo "hosthdr=$(c --header 'Host: example.com' https://httpbin.org/get)"
EOF
chmod +x "$WORK/net.sh"
HOSTPORT=18080
# Сервер на loopback хоста отдаёт пустую папку, а не текущую: из VM ничего не прочитать,
# даже если проверка провалится.
mkdir -p "$WORK/empty"
python3 -m http.server "$HOSTPORT" --bind 127.0.0.1 --directory "$WORK/empty" >/dev/null 2>&1 & srv=$!
# Контроль: сервер на хосте отвечает. Без этого «blocked» из VM ничего не доказывает —
# сервер мог просто не подняться (порт занят).
hostlo_up=no
for _ in 1 2 3 4 5 6 7 8 9 10; do
  curl -fsS -m 2 -o /dev/null "http://127.0.0.1:$HOSTPORT/" 2>/dev/null && { hostlo_up=yes; break; }
  sleep 0.5
done
out=$(vm --no-net --net-rule 'allow@dns,allow@httpbin.org:tcp:443' --tls-intercept \
  -e HOSTPORT=$HOSTPORT -v "$WORK/net.sh:/net.sh:ro" "$IMG" -- /net.sh)
kill $srv 2>/dev/null
check "разрешённый хост открыт"                   open    "$(val allowed)"
check "чужой хост закрыт"                         blocked "$(val other)"
check "IP напрямую закрыт"                        blocked "$(val ip)"
check "контроль: сервер на loopback хоста отвечает" yes   "$hostlo_up"
if [[ "$hostlo_up" == yes ]]; then
  check "loopback хоста закрыт"                   blocked "$(val hostlo)"
else
  bad "loopback хоста закрыт (не проверено: сервер на 127.0.0.1:$HOSTPORT не поднялся)"
fi
check "подмена SNI закрыта"                       blocked "$(val sni)"
check "подмена Host закрыта"                      blocked "$(val hosthdr)"

if [[ "${RESOLVER:-}" == 1 ]]; then
  echo "== Резолвер"
  got=$(vm --no-net --net-rule 'allow@dns' "$IMG" -- sh -c '
    nslookup httpbin.org 2>/dev/null | grep -A2 "^Name" | grep -q Address && printf "allowed=ok " || printf "allowed=fail "
    nslookup selftest-exfil.example.org >/tmp/d 2>&1; grep -qi nxdomain /tmp/d && echo "other=nxdomain" || echo "other=answered"')
  check "разрешённое имя резолвится"                 allowed=ok     "${got%% *}"
  check "чужое имя → NXDOMAIN"                      other=nxdomain "${got##* }"
fi

if [[ "${DOCKER:-}" == 1 ]]; then
  echo "== Docker внутри VM"
  name=selftest-dind-$$
  msb run -d -q -n "$name" -m 4G -c 4 ${DNS_ARGS[@]+"${DNS_ARGS[@]}"} \
    --mount-owned /var/lib/docker:kind=disk,size=10G "$DIND_IMG" >/dev/null
  for _ in $(seq 1 30); do msb exec "$name" -- docker info >/dev/null 2>&1 && break; sleep 1; done
  got=$(msb exec "$name" -- sh -c 'docker run --rm '"$PG_IMG"' postgres --version >/dev/null 2>&1 && echo ok || echo fail')
  msb stop "$name" >/dev/null 2>&1; msb rm "$name" >/dev/null 2>&1
  check "docker run postgres внутри VM" ok "$got"
fi

echo
echo "Итог: $pass PASS, $fail FAIL, $warn WARN"
(( fail == 0 ))
