#!/bin/bash
# The ColumnStore entrypoint's system catalog check (build_syscat_if_failed): a first build that
# failed because the DBRM did not answer yet runs again once it answers; a build that succeeded, or
# a catalog that exists, is not run again; a second failure is reported. dbbuilder is a stub.
# Usage: unit_checks.sh
HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/../../columnstore_entrypoint.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
CS_LOG_DIR="$work"
log() { echo "log: $*"; }
# the stub dbbuilder appends what $DBBUILDER_SAYS says; gosu runs it as is
gosu() { shift; "$@"; }
mkdir -p "$work/bin"
cat >"$work/bin/dbbuilder" <<'STUB'
#!/bin/bash
echo "run" >>"$CS_LOG_DIR/runs"
echo "$DBBUILDER_SAYS"
STUB
chmod +x "$work/bin/dbbuilder"
eval "$(sed -n '/^syscat_last_result()/,/^}/p;/^build_syscat_if_failed()/,/^}/p' "$SCRIPT" | sed "s#/usr/bin/dbbuilder#$work/bin/dbbuilder#")"
export CS_LOG_DIR
fails=0
check() {
	local name="$1" want_rc="$2" want_runs="$3" rc runs
	build_syscat_if_failed >/dev/null
	rc=$?
	runs=$(cat "$work/runs" 2>/dev/null | wc -l | tr -d ' ')
	if [ "$rc" = "$want_rc" ] && [ "$runs" = "$want_runs" ]; then
		echo "PASS $name"
	else
		echo "FAIL $name: rc $rc (want $want_rc), dbbuilder runs $runs (want $want_runs)"
		fails=$((fails + 1))
	fi
	rm -f "$work/runs"
}
printf 'Creating System Catalog...\nBuild system catalog was not successful.   Creating TableName column OID: 1001 a BRM Allocate extent error.\n' >"$work/dbbuilder.log"
DBBUILDER_SAYS="System Catalog created" check "failed first build: run again" 0 1
DBBUILDER_SAYS="System Catalog created" check "built: not run again" 0 0
printf 'Build system catalog was not successful.\n' >>"$work/dbbuilder.log"
DBBUILDER_SAYS="Build system catalog was not successful." check "failed twice: reported" 1 1
: >"$work/dbbuilder.log"
check "no build logged: nothing run" 0 0
exit "$fails"
