#!/usr/bin/env bash
# Проверка из ADR-002: microsandbox под отдельным пользователем _agentproxy.
#   sudo ./agentproxy-test.sh test [DNS]  # создать пользователя, прогнать проверки, лог в agentproxy-test.log
#   sudo ./agentproxy-test.sh diag        # после test: почему не монтируется рабочая копия, лог в agentproxy-diag.log
#   sudo ./agentproxy-test.sh cleanup     # удалить всё, что создал test
# DNS — сервер для VM, например 192.168.10.1, если публичные резолверы из VM не отвечают.
#
# Что создаёт test:
#   пользователь и группа _agentproxy (скрытые, без shell и пароля), домашняя /var/lib/box (700)
#   копия microsandbox в /opt/box/microsandbox (с меткой: cleanup удаляет только созданное test)
#   тестовая рабочая копия ./ws-agentproxy и ACL list,search для _agentproxy на каталогах выше неё
#   (от домашнего каталога до клона): msb открывает каждый каталог пути, одного search ему мало
#   (EACCES при монтировании)
set -uo pipefail

[[ $EUID -eq 0 ]] || { echo "запусти через sudo"; exit 1; }
ME=${SUDO_USER:?запусти через sudo от своего пользователя}
MYHOME=$(dscl . -read "/Users/$ME" NFSHomeDirectory | awk '{print $2}')
HERE=$(cd "$(dirname "$0")" && pwd -P)
SVC=_agentproxy
SVC_HOME=/var/lib/box
OPT_DIR=/opt/box
MSB_DIR=$OPT_DIR/microsandbox
MARK=.agentproxy-test # метка: каталог создал этот скрипт, cleanup может его удалить
WS="$HERE/ws-agentproxy"
LOG="$HERE/agentproxy-test.log"
# Каталоги от домашнего до клона: клон не обязан лежать в ~/Projects.
TRAVERSE=("$HERE")
d=$(dirname "$HERE")
while [[ "$d" == "$MYHOME"/* ]]; do TRAVERSE=("$d" "${TRAVERSE[@]}"); d=$(dirname "$d"); done
[[ "$HERE" == "$MYHOME"/* ]] && TRAVERSE=("$MYHOME" "${TRAVERSE[@]}")
ACL_RIGHTS="allow list,add_file,search,add_subdirectory,delete_child,readattr,writeattr,readextattr,writeextattr,readsecurity,read,write,append,execute,delete,file_inherit,directory_inherit"

# Пустой массив под set -u в bash 3.2 (macOS) — «unbound variable»: раскрываем через ${A[@]+…}.
DNS_ARGS=(); [[ -n "${2:-}" ]] && DNS_ARGS=(--dns-nameserver "$2")

as_svc() { sudo -u "$SVC" env HOME="$SVC_HOME" MSB_HOME="$SVC_HOME/msb" "$@"; }
as_me()  { sudo -u "$ME" "$@"; }
msb_svc() { as_svc "$MSB_DIR/bin/msb" "$@"; }
vm_svc() { local cmd=$1; shift; msb_svc "$cmd" ${DNS_ARGS[@]+"${DNS_ARGS[@]}"} "$@"; }
# run CMD… — команда setup: при ошибке сообщить и вернуть код ≠ 0 (set -e внутри
# setup && test_run не действует, поэтому проверки явные).
run() { "$@" || { echo "setup: не удалось: $*" >&2; return 1; }; }

cleanup() {
  if id "$SVC" >/dev/null 2>&1 && [[ -x "$MSB_DIR/bin/msb" ]]; then
    for n in $(msb_svc ls -q 2>/dev/null); do msb_svc stop "$n" >/dev/null 2>&1; msb_svc rm "$n" >/dev/null 2>&1; done
  fi
  pkill -u "$SVC" 2>/dev/null
  for d in "${TRAVERSE[@]}"; do
    chmod -a "user:$SVC allow list,search" "$d" 2>/dev/null
    chmod -a "user:$SVC allow search" "$d" 2>/dev/null
  done
  rm -rf "$WS"
  dscl . -delete "/Users/$SVC" 2>/dev/null
  dscl . -delete "/Groups/$SVC" 2>/dev/null
  rm -rf "$SVC_HOME"
  # Только то, что создал test: чужой /opt/box (или microsandbox в нём) не трогаем.
  [[ -e "$MSB_DIR/$MARK" ]] && rm -rf "$MSB_DIR"
  [[ -e "$OPT_DIR/$MARK" ]] && rm -rf "$OPT_DIR"
  echo "cleanup: готово (пользователь, группа, $MSB_DIR, $SVC_HOME, ACL, $WS удалены)"
}

setup() {
  local id free=""
  for id in $(seq 450 499); do
    dscl . -list /Users UniqueID | awk '{print $2}' | grep -qx "$id" && continue
    dscl . -list /Groups PrimaryGroupID | awk '{print $2}' | grep -qx "$id" && continue
    free=$id
    break
  done
  [[ -n "$free" ]] || { echo "setup: нет свободного uid/gid в 450–499" >&2; return 1; }
  id=$free
  if [[ -e "$MSB_DIR" && ! -e "$MSB_DIR/$MARK" ]]; then
    echo "setup: $MSB_DIR уже есть и создан не этим скриптом — не трогаю" >&2
    return 1
  fi
  run dscl . -create "/Groups/$SVC" PrimaryGroupID "$id" || return 1
  run dscl . -create "/Groups/$SVC" RealName "box agent proxy" || return 1
  run dscl . -create "/Users/$SVC" UniqueID "$id" || return 1
  run dscl . -create "/Users/$SVC" PrimaryGroupID "$id" || return 1
  run dscl . -create "/Users/$SVC" UserShell /usr/bin/false || return 1
  run dscl . -create "/Users/$SVC" NFSHomeDirectory "$SVC_HOME" || return 1
  run dscl . -create "/Users/$SVC" RealName "box agent proxy" || return 1
  run dscl . -create "/Users/$SVC" IsHidden 1 || return 1
  run dscl . -create "/Users/$SVC" Password '*' || return 1
  run mkdir -p "$SVC_HOME/msb" || return 1
  run chown -R "$SVC:$SVC" "$SVC_HOME" || return 1
  run chmod 700 "$SVC_HOME" || return 1

  if [[ ! -e "$OPT_DIR" ]]; then
    run mkdir -p "$OPT_DIR" || return 1
    touch "$OPT_DIR/$MARK"
    run chown root:wheel "$OPT_DIR" || return 1
    run chmod go-w "$OPT_DIR" || return 1
  fi
  run mkdir -p "$MSB_DIR" || return 1
  touch "$MSB_DIR/$MARK"
  run cp -RP "$MYHOME/.microsandbox/bin" "$MYHOME/.microsandbox/lib" "$MSB_DIR/" || return 1
  run chown -R root:wheel "$MSB_DIR" || return 1
  run chmod -R go-w "$MSB_DIR" || return 1

  run as_me mkdir -p "$WS" || return 1
  run as_me git -C "$WS" init -q || return 1
  run as_me sh -c "echo original > '$WS/a.txt' && git -C '$WS' add . && git -C '$WS' -c user.name=t -c user.email=t@t commit -qm init" || return 1
  for d in "${TRAVERSE[@]}"; do run chmod +a "user:$SVC allow list,search" "$d" || return 1; done
  # Файлы агента на хосте принадлежат _agentproxy с правами 0600, поэтому доступ мне тоже через наследуемый ACL.
  run chmod -R +a "user:$SVC $ACL_RIGHTS" "$WS" || return 1
  run chmod -R +a "user:$ME $ACL_RIGHTS" "$WS" || return 1
  echo "setup: uid=$id, microsandbox в $MSB_DIR, рабочая копия $WS"
}

test_run() {
  echo "== microsandbox под $SVC"
  msb_svc doctor 2>&1 | grep -E '✓|✗|!' | sed 's/^/  /'
  msb_svc pull alpine 2>&1 | tail -1 | sed 's/^/  /'
  local s e
  s=$(python3 -c 'import time;print(time.time())')
  vm_svc run --no-tty --no-stdin alpine -- true && e=$(python3 -c 'import time;print(time.time())') \
    && python3 -c "print(f'  run → exit: {$e-$s:.2f} с')" || echo "  FAIL: run под $SVC"

  echo "== Изоляция токена от моего пользователя"
  as_svc env SELFTEST_TOK=selftest-real-value-42 "$MSB_DIR/bin/msb" create -q -n envprobe ${DNS_ARGS[@]+"${DNS_ARGS[@]}"} \
    --tls-intercept --secret 'SELFTEST_TOK:headers=[Authorization]@httpbin.org' alpine >/dev/null 2>&1
  sleep 1
  local seen=0 own=0 p
  for p in $(pgrep -u "$SVC"); do
    as_me ps -E -ww -p "$p" -o command= 2>/dev/null | grep -q 'selftest-real-value-[4]2' && seen=$((seen+1))
    ps -E -ww -p "$p" -o command= 2>/dev/null | grep -q 'selftest-real-value-[4]2' && own=$((own+1))
  done
  echo "  процессов $SVC с токеном в окружении (видно root): $own"
  [[ "$seen" == 0 ]] && echo "  PASS: мой пользователь не видит токен в ps -E" || echo "  FAIL: токен виден моему пользователю ($seen процессов)"
  as_me ls "$SVC_HOME" >/dev/null 2>&1 && echo "  FAIL: мой пользователь читает $SVC_HOME" || echo "  PASS: $SVC_HOME закрыт для моего пользователя"
  out=$(msb_svc exec --no-tty --no-stdin envprobe -- sh -c 'apk add -q curl >/dev/null 2>&1; curl -s -o /dev/null -w %{http_code} -H "Authorization: Bearer $SELFTEST_TOK" https://httpbin.org/bearer')
  [[ "$out" == 200 ]] && echo "  PASS: подмена работает под $SVC" || echo "  FAIL: подмена под $SVC (код $out)"
  msb_svc stop envprobe >/dev/null 2>&1; msb_svc rm envprobe >/dev/null 2>&1

  echo "== Рабочая копия: агент пишет от $SVC"
  vm_svc run --no-tty --no-stdin --no-net -v "$WS:/w:stat-virt=relaxed" -v "$WS/.git:/w/.git:ro,stat-virt=relaxed" alpine -- sh -c '
    echo edited >> /w/a.txt && echo new > /w/new.txt && mkdir -p /w/dir && echo x > /w/dir/b.txt &&
    printf "#!/bin/sh\necho hi\n" > /w/run.sh && chmod +x /w/run.sh && echo "  агент: файлы записаны"' \
    || echo "  FAIL: агент не смог писать в рабочую копию"
  echo "  владельцы на хосте:"
  ls -ln "$WS" "$WS/dir" | awk 'NF>=9{printf "    %s uid=%s %s\n",$1,$3,$NF}'
  echo "  я (git status):"
  as_me git -C "$WS" status --short 2>&1 | sed 's/^/    /'
  as_me git -C "$WS" add -A 2>&1 | sed 's/^/    add: /'
  as_me git -C "$WS" -c user.name=t -c user.email=t@t commit -qm agent 2>&1 | sed 's/^/    commit: /'
  as_me git -C "$WS" log --oneline -1 | sed 's/^/    последний коммит: /'
  as_me sh -c "echo mine >> '$WS/new.txt'" && echo "  PASS: я правлю файл агента" || echo "  FAIL: я не могу править файл агента"
  as_me test -x "$WS/run.sh" && echo "  run.sh исполняемый на хосте" || echo "  run.sh НЕ исполняемый на хосте"
  as_me rm -rf "$WS/dir" && echo "  PASS: я удаляю каталог агента" || echo "  FAIL: я не могу удалить каталог агента"
}

# Почему msb под _agentproxy не монтирует рабочую копию из моего домашнего каталога.
SHARED_WS=/Users/Shared/box-ws-agentproxy
diag() {
  echo "== Доступ _agentproxy обычными инструментами"
  as_svc ls -la "$WS" 2>&1 | head -4 | sed 's/^/  ls: /'
  as_svc sh -c "echo probe > '$WS/.probe' && rm '$WS/.probe'" && echo "  запись: ok" || echo "  запись: FAIL"
  as_svc /bin/ls -d "${TRAVERSE[@]}" 2>&1 | sed 's/^/  проход: /'
  as_svc /bin/ls "$MYHOME" >/dev/null 2>&1 && echo "  чтение списка ~: ok" || echo "  чтение списка ~: нет (ожидаемо, только search)"

  echo "== Системные логи упавших песочниц"
  for n in $(msb_svc ls -q 2>/dev/null); do
    echo "  -- $n"
    msb_svc logs --source system "$n" 2>&1 | grep -iE 'denied|permission|error|mount|EACCES|errno' | tail -8 | sed 's/^/    /'
    msb_svc rm "$n" >/dev/null 2>&1
  done

  echo "== Монтирование с --debug"
  local spec
  for spec in "$WS:/w:stat-virt=relaxed" "$WS:/w:ro,stat-virt=relaxed" "$WS:/w:stat-virt=off"; do
    echo "  -- $spec"
    vm_svc run --no-tty --no-stdin --no-net --debug -v "$spec" alpine -- ls /w 2>&1 \
      | grep -iE 'denied|permission|mount|errno|a\.txt' | tail -6 | sed 's/^/    /'
  done

  echo "== Папка вне домашнего каталога: $SHARED_WS"
  mkdir -p "$SHARED_WS" && chown "$ME" "$SHARED_WS" && chmod 700 "$SHARED_WS"
  chmod +a "user:$SVC $ACL_RIGHTS" "$SHARED_WS"
  vm_svc run --no-tty --no-stdin --no-net -v "$SHARED_WS:/w:stat-virt=relaxed" alpine -- sh -c 'echo new > /w/new.txt && echo "  агент: записал"' 2>&1 | tail -3
  /bin/ls -ln "$SHARED_WS" | awk 'NF>=9{printf "  %s uid=%s %s\n",$1,$3,$NF}'
  as_me cat "$SHARED_WS/new.txt" >/dev/null 2>&1 && echo "  я читаю файл агента: ok" || echo "  я читаю файл агента: нет"
  rm -rf "$SHARED_WS"
}

case "${1:-}" in
  test)    { cleanup >/dev/null 2>&1; setup && test_run; } 2>&1 | tee "$LOG"; chown "$ME" "$LOG" ;;
  diag)    diag 2>&1 | tee "$HERE/agentproxy-diag.log"; chown "$ME" "$HERE/agentproxy-diag.log" ;;
  cleanup) cleanup; rm -rf "$SHARED_WS" ;;
  *)       echo "usage: sudo $0 test|diag [DNS]|cleanup"; exit 1 ;;
esac
