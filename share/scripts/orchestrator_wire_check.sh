#!/bin/sh
# orchestrator_wire_check.sh <manifest.json> <wire>
#
# The orchestrator contract wire an enterprise orchestrator executable's manifest declares
# ("wire": N; none: 1, the first contract) must be the wire this build signs it for
# (pluginsig.OrchestratorWireVersion, the Makefile's ORCHESTRATOR_WIRE_VERSION): a build never signs
# an executable for a contract its source does not speak, or a replication-manager of that wire
# would send it what it does not know (a proxy's VM, at wire 2). Called by `make plugins-enterprise`
# for every orchestrator-* source; exit 0 when they match, 1 otherwise with the reason on stderr.
set -u
m=${1:?usage: orchestrator_wire_check.sh <manifest.json> <wire>}
want=${2:-}
name=$(basename "$m" .manifest.json)
[ -n "$want" ] || { echo "orchestrator wire: $name: this build has no orchestrator wire (pluginsig.OrchestratorWireVersion)" >&2; exit 1; }
# one "wire" key whose whole value is a number (quoted or not); none is wire 1; several, or one
# whose value is not a number ("2abc", 2.5), is refused: the manifest does not say which contract
# its source speaks
w=1
if [ -f "$m" ]; then
	keys=$(grep -o '"wire"[[:space:]]*:' "$m" | wc -l | tr -d ' ')
	case "$keys" in
	0) ;;
	1)
		v=$(grep -oE '"wire"[[:space:]]*:[[:space:]]*("[0-9]+"|[0-9]+)[[:space:]]*([,}]|$)' "$m" | sed -E 's/^"wire"[[:space:]]*:[[:space:]]*"?([0-9]+).*/\1/')
		[ -n "$v" ] || { echo "orchestrator wire: $name: the \"wire\" of its manifest is not a number" >&2; exit 1; }
		w=$v
		;;
	*) echo "orchestrator wire: $name: its manifest has $keys \"wire\" keys, which one its source speaks is unknown" >&2; exit 1 ;;
	esac
fi
[ "$w" = "$want" ] && exit 0
echo "orchestrator wire: $name declares wire $w in its manifest, this build signs orchestrator wire $want" >&2
exit 1
