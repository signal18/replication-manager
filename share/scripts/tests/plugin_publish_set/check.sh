#!/usr/bin/env bash
# Check of share/scripts/plugin_publish_set.sh with the real plugin names of this checkout (make
# plugin-signed-names) and fake binaries: every family the build signs is published (the log, the
# replication and the archive plugins at the root, the enterprise ones in enterprise/), and the check
# fails when a built plugin is missing from the published set (v4.0.3 and 3.1.55 published no
# replplugin-* and no archiveplugin-*).
#
# Usage: share/scripts/tests/plugin_publish_set/check.sh     (no network, no Go build, no Docker)
set -u
ROOT="$(cd "$(dirname "$0")/../../../.." && pwd)"
SCRIPT="$ROOT/share/scripts/plugin_publish_set.sh"
T=$(mktemp -d "${TMPDIR:-/tmp}/plugin-publish.XXXXXX") || exit 2
trap '[ -n "$T" ] && [ -d "$T" ] && rm -rf -- "$T"' EXIT
fail=0
ok() { echo "ok   $1"; }
ko() { echo "FAIL $1"; fail=1; }

names=$(make -s -C "$ROOT" plugin-signed-names) || { echo "make plugin-signed-names failed"; exit 2; }
for family in plugin- replplugin- archiveplugin-; do
	echo "$names" | grep -q "^$family" && ok "the build signs $family* plugins" || ko "the build signs no $family* plugin"
done

B="$T/build" W="$T/wire-v9"
mkdir -p "$B" "$T/src/repl-fake-cdc"
for n in $names plugin-licence repl-fake-cdc snapshotplugin-fake; do echo "bin $n" > "$B/$n"; done
echo '{"tier": "enterprise"}' > "$B/snapshotplugin-fake.manifest.json"
printf 'repl-fake-cdc\n' > "$T/enterprise.list"

if sh "$SCRIPT" publish "$B" "$W" "$T/enterprise.list" "$T/src" $names > "$T/out" 2>&1; then
	ok "publish: the published set is the built set"
else
	ko "publish failed:"; cat "$T/out"
fi
for n in $names; do [ -f "$W/$n" ] || ko "$n not published at the root"; done
echo "$names" | grep -E '^(replplugin|archiveplugin)-' | while read -r n; do [ -f "$W/$n" ] && echo "ok   $n published"; done
[ -f "$W/enterprise/repl-fake-cdc" ] && ok "enterprise (list) in enterprise/" || ko "repl-fake-cdc not in enterprise/"
[ -f "$W/enterprise/snapshotplugin-fake" ] && [ -f "$W/enterprise/snapshotplugin-fake.manifest.json" ] && ok "enterprise (manifest) in enterprise/ with its manifest" || ko "snapshotplugin-fake not in enterprise/"
[ ! -e "$W/plugin-licence" ] && [ ! -e "$W/enterprise/plugin-licence" ] && ok "plugin-licence never published" || ko "plugin-licence published"
[ ! -e "$W/repl-fake-cdc" ] && ok "an enterprise plugin never at the root" || ko "repl-fake-cdc at the root"

# the regression: a family built but left out of the copy
victim=$(echo "$names" | grep -m1 '^replplugin-')
rm -f "$W/$victim"
if sh "$SCRIPT" check "$B" "$W" > "$T/out" 2>&1; then ko "check passed with $victim missing"
else grep -q "$victim is in .* but NOT published" "$T/out" && ok "check fails and names $victim when it is missing" || ko "check failed without naming $victim"; fi
echo "bin $victim" > "$W/$victim"
echo other > "$W/enterprise/repl-fake-cdc"
sh "$SCRIPT" check "$B" "$W" > /dev/null 2>&1 && ko "check passed with a changed binary" || ok "check fails on a published binary that is not the built one"
echo "bin repl-fake-cdc" > "$W/enterprise/repl-fake-cdc"
echo x > "$W/plugin-stale"
sh "$SCRIPT" check "$B" "$W" > /dev/null 2>&1 && ko "check passed with a binary not built" || ok "check fails on a published binary this build did not make"
rm -f "$W/plugin-stale"
sh "$SCRIPT" check "$B" "$W" > /dev/null 2>&1 && ok "check passes again on the built set" || ko "check fails on the built set"
rm -f "$W/enterprise/snapshotplugin-fake.manifest.json"
sh "$SCRIPT" check "$B" "$W" > /dev/null 2>&1 && ko "check passed without an enterprise manifest" || ok "check fails when an enterprise manifest is not published"
cp "$B/snapshotplugin-fake.manifest.json" "$W/enterprise/"
sh "$SCRIPT" publish "$B" "$T/w3" "$T/enterprise.list" "$T/src" $names plugin-x.y > /dev/null 2>&1 && ko "publish passed with a dotted name" || ok "publish fails on a plugin name with a dot"
# an enterprise plugin found by the signer source dir only
mkdir -p "$T/src/plugin-ent-src"; echo "bin plugin-ent-src" > "$B/plugin-ent-src"
sh "$SCRIPT" publish "$B" "$T/w4" "$T/enterprise.list" "$T/src" $names > /dev/null 2>&1 && [ -f "$T/w4/enterprise/plugin-ent-src" ] && ok "enterprise (signer source dir) in enterprise/" || ko "plugin-ent-src not in enterprise/"
rm -f "$B/plugin-ent-src"
# a public plugin signed but absent from the build dir
rm -f "$B/$victim"
sh "$SCRIPT" publish "$B" "$T/w2" "$T/enterprise.list" "$T/src" $names > /dev/null 2>&1 && ko "publish passed with $victim not built" || ok "publish fails when a signed plugin is not in the build dir"

# The set directory: the log wire, and the orchestrator wire when it is above 1. Two releases of one
# log wire and two orchestrator wires never share a set: an instance refuses an orchestrator
# executable of another wire, and each publish replaces its set.
logw=$(grep -m1 'WireVersion = ' "$ROOT/cluster/logplugin/plugins/wire/wire.go" | awk '{print $NF}')
orchw=$(sed -n 's/^const OrchestratorWireVersion = \([0-9][0-9]*\).*/\1/p' "$ROOT/cluster/pluginsig/pluginsig.go")
want="wire-v$logw"; [ "$orchw" != 1 ] && want="$want-orchestrator$orchw"
d=$(make -s -C "$ROOT" plugin-set-dir)
case "$d" in */embedded/"$want") ok "release set $d (orchestrator wire $orchw)" ;; *) ko "release set $d, want .../embedded/$want" ;; esac
d=$(make -s -C "$ROOT" plugin-set-dir PLUGIN_CHANNEL=nightly)
case "$d" in */embedded/nightly/"$want") ok "nightly set $d" ;; *) ko "nightly set $d, want .../embedded/nightly/$want" ;; esac
d=$(make -s -C "$ROOT" plugin-set-dir ORCHESTRATOR_WIRE_VERSION=1)
case "$d" in */embedded/"wire-v$logw") ok "orchestrator wire 1 keeps the set of the releases before: $d" ;; *) ko "orchestrator wire 1: $d, want .../embedded/wire-v$logw" ;; esac
# a source that declares the orchestrator wire and no number read: no set name, never wire-v<N>
for bad in "" "x"; do
	d=$(make -s -C "$ROOT" plugin-set-dir ORCHESTRATOR_WIRE_VERSION="$bad" 2>"$T/sd") && ko "a set named without the orchestrator wire ('$bad'): $d" || { grep -q "no orchestrator wire read" "$T/sd" && ok "no set name without the orchestrator wire ('$bad')" || ko "no reason without the orchestrator wire ('$bad')"; }
done

# An orchestrator executable is signed only for the wire its manifest declares (none = 1).
WC="$ROOT/share/scripts/orchestrator_wire_check.sh"
echo '{"name": "orchestrator-x", "kind": "orchestrator"}' > "$T/orchestrator-x.manifest.json"
echo '{"name": "orchestrator-y", "kind": "orchestrator", "wire": 2}' > "$T/orchestrator-y.manifest.json"
sh "$WC" "$T/orchestrator-x.manifest.json" 1 2>/dev/null && ok "a manifest without a wire is wire 1" || ko "a manifest without a wire refused for wire 1"
sh "$WC" "$T/orchestrator-x.manifest.json" 2 2>"$T/wc" && ko "a wire-1 executable signed for wire 2" || { grep -q "declares wire 1.*wire 2" "$T/wc" && ok "a wire-1 executable is never signed for wire 2, and says why" || ko "wire check without its reason"; }
sh "$WC" "$T/orchestrator-y.manifest.json" 2 2>/dev/null && ok "a wire-2 manifest for a wire-2 build" || ko "a wire-2 manifest refused by a wire-2 build"
sh "$WC" "$T/orchestrator-y.manifest.json" 1 2>/dev/null && ko "a wire-2 executable signed for wire 1" || ok "a wire-2 executable is never signed for wire 1"
sh "$WC" "$T/orchestrator-y.manifest.json" "" 2>/dev/null && ko "signed by a build without the orchestrator wire" || ok "a build without the orchestrator wire signs no orchestrator"
printf '{"name":"orchestrator-q","wire":"2","kind":"orchestrator"}' > "$T/orchestrator-q.manifest.json"
sh "$WC" "$T/orchestrator-q.manifest.json" 2 2>/dev/null && ok "a quoted wire is read as its number" || ko "a quoted wire 2 refused by a wire-2 build"
printf '{"name":"orchestrator-z","wire":1,"requires":{"wire":2}}' > "$T/orchestrator-z.manifest.json"
sh "$WC" "$T/orchestrator-z.manifest.json" 2 2>"$T/wc" && ko "a manifest with two wire keys signed" || { grep -q '2 "wire" keys' "$T/wc" && ok "a manifest with two wire keys is refused, and says why" || ko "two wire keys refused without the reason"; }
sh "$WC" "$T/orchestrator-z.manifest.json" 1 2>/dev/null && ko "a manifest with two wire keys signed for wire 1" || ok "two wire keys are refused whatever the build's wire"
printf '{"name":"orchestrator-n","wire":"two"}' > "$T/orchestrator-n.manifest.json"
sh "$WC" "$T/orchestrator-n.manifest.json" 1 2>"$T/wc" && ko "a wire that is not a number read as 1" || { grep -q "not a number" "$T/wc" && ok "a wire that is not a number is refused, and says why" || ko "a wire that is not a number refused without the reason"; }
for v in '"2abc"' '2.5' '"2" x'; do
	printf '{"name":"orchestrator-v","wire":%s}' "$v" > "$T/orchestrator-v.manifest.json"
	sh "$WC" "$T/orchestrator-v.manifest.json" 2 2>/dev/null && ko "the wire $v read as 2" || ok "the wire $v is not a number: refused"
done
printf '{\n  "name": "orchestrator-w",\n  "wire": 2\n}\n' > "$T/orchestrator-w.manifest.json"
sh "$WC" "$T/orchestrator-w.manifest.json" 2 2>/dev/null && ok "a pretty-printed wire 2, last key of its object" || ko "a pretty-printed wire 2 refused"

[ $fail = 0 ] && echo "PASS" || echo "FAILED"
exit $fail
