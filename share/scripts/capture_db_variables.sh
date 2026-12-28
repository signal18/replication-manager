#!/bin/sh
# replication-manager - capture the option lists of the database release series (#2696).
#
#   share/scripts/capture_db_variables.sh [flavor:series ...]
#
# For each series (mariadb:11.4, mysql:8.0, ...; the default list below when none is given), runs
# the server's `--verbose --help` on the official Docker image of the series (docker.io/library,
# tag <series>: its latest patch), every plugin of the image loaded so that their options are
# listed too, and writes share/opensvc/variables/<flavor>-<series>.txt: the options, normalized
# (config.NormalizeConfigVarName), sorted, one per line (go run ./tools/dbvariables). One
# container at a time, removed after; 1 GB of memory (the help print is killed at 128 MiB).
# A failed capture leaves the series' file as it was. SOURCES.txt records the version captured.
# Run from the repository root. Nothing of the host goes into the files.
set -u
export LC_ALL=C

DEFAULT_SERIES="
mariadb:10.3 mariadb:10.4 mariadb:10.5 mariadb:10.6 mariadb:10.7 mariadb:10.8 mariadb:10.9
mariadb:10.10 mariadb:10.11 mariadb:11.0 mariadb:11.1 mariadb:11.2 mariadb:11.3 mariadb:11.4
mariadb:11.5 mariadb:11.6 mariadb:11.7 mariadb:11.8 mariadb:12.0 mariadb:12.1 mariadb:12.2
mariadb:12.3 mariadb:13.0 mariadb:13.1
mysql:5.7 mysql:8.0 mysql:8.1 mysql:8.2 mysql:8.3 mysql:8.4 mysql:9.0 mysql:9.1 mysql:9.2
mysql:9.3 mysql:9.4 mysql:9.5 mysql:9.6 mysql:9.7
"
OUT=share/opensvc/variables
MEMORY=${CAPTURE_MEMORY:-1g}
[ -d share/opensvc ] || { echo "run from the repository root (share/opensvc missing)" >&2; exit 1; }
mkdir -p "$OUT"
SERIES=${*:-$DEFAULT_SERIES}
TMP=$(mktemp -d "${TMPDIR:-/tmp}/dbvariables.XXXXXX")
trap 'rm -rf "$TMP"' EXIT INT TERM
go build -o "$TMP/dbvariables" ./tools/dbvariables || exit 1

# inside the container: the help without, then with, every plugin of the plugin directory; the
# version on the first line
INNER='B=$(command -v mariadbd || command -v mysqld)
"$B" --version | head -1
echo "@@PLAIN@@"
"$B" --no-defaults --verbose --help 2>/dev/null
PD=$("$B" --no-defaults --verbose --help 2>/dev/null | awk "\$1==\"plugin-dir\" || \$1==\"plugin_dir\" {print \$2}")
ARGS=""
for f in "$PD"/*.so; do [ -f "$f" ] && ARGS="$ARGS --plugin-load-add=$(basename "$f")"; done
echo "@@PLUGINS@@"
echo "plugin dir $PD, $(echo $ARGS | wc -w) plugins" >&2
"$B" --no-defaults --plugin-maturity=unknown --verbose --help $ARGS 2>/dev/null || "$B" --no-defaults --verbose --help $ARGS 2>/dev/null'

failed=""
for s in $SERIES; do
	flavor=${s%%:*}
	series=${s#*:}
	image="docker.io/library/$flavor:$series"
	file="$OUT/$flavor-$series.txt"
	echo "== $image" >&2
	if ! docker pull -q "$image" >/dev/null 2>&1; then
		echo "   pull failed, $file left as it is" >&2
		failed="$failed $s"
		continue
	fi
	docker run --rm --memory "$MEMORY" --user mysql --entrypoint sh "$image" -c "$INNER" >"$TMP/out" 2>"$TMP/err"
	ver=$(head -1 "$TMP/out")
	sed -n '/^@@PLAIN@@$/,/^@@PLUGINS@@$/p' "$TMP/out" | "$TMP/dbvariables" >"$TMP/plain" 2>/dev/null
	sed -n '/^@@PLUGINS@@$/,$p' "$TMP/out" | "$TMP/dbvariables" >"$TMP/plugins" 2>/dev/null
	# the print with the plugins when it is complete (a superset), the plain one otherwise
	if [ -s "$TMP/plugins" ] && [ -s "$TMP/plain" ] && [ -z "$(comm -23 "$TMP/plain" "$TMP/plugins")" ]; then
		cp "$TMP/plugins" "$TMP/list"
	elif [ -s "$TMP/plain" ]; then
		cp "$TMP/plain" "$TMP/list"
		echo "   the print with the plugins is incomplete, the plain one kept" >&2
	else
		echo "   no complete --verbose --help output, $file left as it is" >&2
		head -5 "$TMP/out" >&2
		tail -5 "$TMP/err" >&2
		failed="$failed $s"
		docker rmi -f "$image" >/dev/null 2>&1
		continue
	fi
	mv "$TMP/list" "$file"
	[ -z "${CAPTURE_DEBUG:-}" ] || sort -u "$TMP/err" | head -40 >&2
	echo "   $(wc -l <"$file" | tr -d ' ') options ($ver)" >&2
	grep -v "^$flavor-$series.txt " "$OUT/SOURCES.txt" 2>/dev/null >"$TMP/sources"
	echo "$flavor-$series.txt $image $ver" | sed 's/  */ /g' >>"$TMP/sources"
	sort "$TMP/sources" >"$OUT/SOURCES.txt"
	docker rmi -f "$image" >/dev/null 2>&1
done
[ -z "$failed" ] || { echo "failed:$failed" >&2; exit 1; }
