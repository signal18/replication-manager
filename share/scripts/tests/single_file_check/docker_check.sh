#!/usr/bin/env bash
# Real Docker check of the config check of the jobs script (dbjobs_new.sh) in the single-file mode of the
# database configuration (#1495). In that mode conf.d holds one replication-manager.cnf without the options
# the check found unknown, and check.d holds the same merge unfiltered. The check (print-defaults:
# create_dummy_config_file, then mariadbd/mysqld --help --verbose) must read check.d: reading the filtered
# file it lost its own marks, and the file flipped at every replication-manager restart.
#
# Per image, the script's print-defaults functions (taken from it with sed) run on a fetched tree, the API
# stubbed (the receiver is a file). It asserts that:
#   1. the check marks the same unknown options (# unknown:...) in single-file mode (an option only check.d
#      holds) as in fragment mode (the option in conf.d, read as before). MariaDB reports a loose_ option it
#      does not know; MySQL 8.0 does not (--help --verbose): nothing to mark there, in either mode;
#   2. where the server reports it, the previous code (OLD_REF, default the parent of the change) does not report the check.d option, so
#      the check can see the bug.
#
# Usage: docker_check.sh [image ...]   default: mariadb:11.8 mysql:8.4
set -u
command -v docker >/dev/null || { echo "FAIL: docker is required"; exit 2; }
cd "$(dirname "$0")/../../../.." || exit 2
SCRIPT=share/configurator/overlay/mariadb/generic/init/dbjobs_new
OLD_REF=${OLD_REF:-$(git log -1 --format=%H -S'etc/mysql/check.d' -- "$SCRIPT" 2>/dev/null)^}
P=sfc_$$; fail=0; ran=0
IMAGES=("$@"); [ ${#IMAGES[@]} -gt 0 ] || IMAGES=(mariadb:11.8 mysql:8.4)
ok() { echo "  ok:   $*"; }
bad() { echo "  FAIL: $*"; fail=1; }
WORK=$(mktemp -d); trap 'docker rm -f "${P}_db" >/dev/null 2>&1; rm -rf "$WORK"' EXIT

FUNCS='/^db_server_binary() {/,/^}/p; /^create_dummy_config_file() {/,/^}/p; /^server_plugin_dir() {/,/^}/p; /^send_mariadb_defaults() {/,/^}/p; /^print_defaults_for_fetch() {/,/^}/p'
sed -n "$FUNCS" "$SCRIPT" >"$WORK/new.sh"
if git cat-file -e "$OLD_REF:$SCRIPT" 2>/dev/null; then git show "$OLD_REF:$SCRIPT" | sed -n "$FUNCS" >"$WORK/old.sh"; else : >"$WORK/old.sh"; fi

# MODE single: conf.d without the unknown option, check.d with it; MODE fragments: conf.d with it
cat >"$WORK/run.sh" <<'EOF'
LVL_DEBUG=DEBUG; LVL_INFO=INFO; LVL_WARN=WARN; LVL_ERROR=ERROR
send_lines_to_api() { echo "api[$3]: $1"; }
API_LOG_FILE=/dev/null
add_ipv6_brackets() { echo "$1"; }
db_owner() { echo "$1"; }
stream_cli() { cat >"$TMP_DIR/received"; }
ENGINES_BUNDLE_MOUNT=/nonexistent
fetch_and_extract_config() {
    rm -rf "$1" && mkdir -p "$1/etc/mysql/conf.d" "$1/etc/mysql/custom.d" || return 1
    if [ "$MODE" = single ]; then
        mkdir -p "$1/etc/mysql/check.d"
        printf '[mysqld]\nmax_connections=4242\n' >"$1/etc/mysql/conf.d/replication-manager.cnf"
        printf '[mysqld]\nmax_connections=4242\nloose_no_such_option_1495=1\n' >"$1/etc/mysql/check.d/replication-manager.cnf"
    else
        printf '[mysqld]\nmax_connections=4242\nloose_no_such_option_1495=1\n' >"$1/etc/mysql/conf.d/01_frag.cnf"
    fi
}
. "$1"
print_defaults_for_fetch 127.0.0.1 4444 /etc/mysql "$TMP_DIR/print-defaults.log" >/dev/null
echo "rc=$?"
echo "marked=$(grep -c '^# unknown:.*no[-_]such[-_]option[-_]1495' "$TMP_DIR/received" 2>/dev/null)"
EOF
chmod -R a+rX "$WORK"
run() { docker exec -e MODE="$2" -e TMP_DIR=/tmp/jobs "${P}_db" bash -c 'rm -rf "$TMP_DIR"; mkdir -p "$TMP_DIR"; bash /check/run.sh "$1" 2>&1' _ "$1"; }
g() { echo "$out" | sed -n "s/^$1=//p" | tail -1; }

for img in "${IMAGES[@]}"; do
  ran=$((ran + 1)); echo "=== $img"
  docker rm -f "${P}_db" >/dev/null 2>&1
  docker run -d --name "${P}_db" -v "$WORK:/check:ro" --entrypoint sleep "$img" 600 >/dev/null || { bad "$img did not start"; continue; }
  out=$(run /check/new.sh fragments); frag=$(g marked)
  [ "$(g rc)" = 0 ] || { bad "fragment mode: rc '$(g rc)'"; echo "$out" | sed 's/^/        /'; }
  out=$(run /check/new.sh single); single=$(g marked)
  [ "$(g rc)" = 0 ] && [ "$single" = "$frag" ] && ok "the check finds the same unknown options in both modes ($single marked)" || { bad "single-file mode marks '$single', fragment mode '$frag'"; echo "$out" | sed 's/^/        /'; }
  if [ "$frag" = 0 ]; then
    echo "  info: this server does not report a loose_ option unknown (--help --verbose): nothing to mark in either mode"
  elif [ -s "$WORK/old.sh" ]; then
    out=$(run /check/old.sh single)
    [ "$(g marked)" = 0 ] && ok "the previous code reads conf.d and misses it: the check sees the bug" || bad "the previous code reports it too (marked '$(g marked)')"
  else
    echo "  info: no previous code at '$OLD_REF', comparison skipped"
  fi
  docker rm -f "${P}_db" >/dev/null 2>&1
done
[ $ran -gt 0 ] || { echo "FAIL: no image ran"; exit 1; }
[ $fail = 0 ] && echo "PASS" || echo "FAIL"
exit $fail
