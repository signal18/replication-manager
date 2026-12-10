#!/usr/bin/env bash
# Check of share/scripts/signer_source_branch.sh on throwaway git repositories: the signer branch the
# enterprise plugins build from, decided by ancestry. A deploy checkout that is a detached HEAD or a
# local merge commit on top of origin/release/X must answer release/X; it answered main, so the
# plugins were built from the signer's main source (RapidSpace, 2026-12-03).
#
# Usage: share/scripts/tests/signer_source_branch/check.sh     (no network, no Docker)
set -u
SCRIPT="$(cd "$(dirname "$0")/../.." && pwd)/signer_source_branch.sh"
T=$(mktemp -d "${TMPDIR:-/tmp}/signer-branch.XXXXXX") || exit 2
trap '[ -n "$T" ] && [ -d "$T" ] && rm -rf -- "$T"' EXIT
fail=0

g() { git -c user.name=t -c user.email=t@example.invalid -c init.defaultBranch=develop "$@"; }
commit() { echo "$1" >"$1" && g add "$1" >/dev/null && g commit -q -m "$1"; }
expect() { # expect <case> <want> [args]
	local name=$1 want=$2; shift 2
	local got; got=$(sh "$SCRIPT" "$@")
	if [ "$got" = "$want" ]; then
		echo "ok   $name: $got"
	else
		echo "FAIL $name: got '$got', want '$want'"; fail=1
	fi
}

# the "remote": develop, a release line cut from it, then each one moves on
g init -q "$T/origin" && cd "$T/origin" || exit 2
commit base
g checkout -q -b release/4.0.1 && commit r1 && commit r2
g checkout -q develop && commit d1
g checkout -q -b gui/marker develop && commit gui1
g checkout -q develop
g clone -q "$T/origin" "$T/w" 2>/dev/null && cd "$T/w" || exit 2

g checkout -q -b release/4.0.1 origin/release/4.0.1
expect "on branch release/4.0.1" release/4.0.1

g checkout -q --detach origin/release/4.0.1
expect "detached at the release tip" release/4.0.1

g checkout -q --detach origin/release/4.0.1~1
expect "detached behind the release tip" release/4.0.1

g checkout -q --detach origin/gui/marker
g merge -q --no-edit origin/release/4.0.1 >/dev/null 2>&1 || { echo "FAIL: setup merge"; exit 2; }
expect "local merge of a GUI branch with the release line (detached)" release/4.0.1
expect "--why names the reason" "release/4.0.1: the checkout contains origin/release/4.0.1" --why

g checkout -q -b local-deploy && g merge -q --no-edit origin/develop >/dev/null 2>&1
expect "a local branch holding the release line and develop" release/4.0.1

g checkout -q develop
expect "on develop" main
g checkout -q --detach origin/develop
expect "detached develop commit" main
g checkout -q -b feature origin/gui/marker
expect "a feature branch without the release line" main

# the release line merged back into develop: develop still builds from main
cd "$T/origin" && g checkout -q develop && g merge -q --no-edit release/4.0.1 >/dev/null 2>&1
cd "$T/w" && g fetch -q && g checkout -q --detach origin/develop
expect "develop after the release line is merged back" main

# a tree the build user does not own (a bind mount built as root): safe.directory set by the script
mkdir -p "$T/home" && cd "$T/w" && g checkout -q --detach origin/release/4.0.1
got=$(HOME="$T/home" GIT_CONFIG_NOSYSTEM=1 sh "$SCRIPT")
[ "$got" = release/4.0.1 ] && echo "ok   no global config: $got" || { echo "FAIL no global config: $got"; fail=1; }

exit $fail
