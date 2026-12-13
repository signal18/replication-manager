#!/bin/sh
# plugin_publish_set.sh — copy the plugin set of a build into its published directory, then check
# that the published set is the built set (make plugin-push).
#
# A plugin family built and signed but left out of the copy never reaches an instance: v4.0.3 and
# 3.1.55 published the log plugins and the enterprise ones, not the replication (replplugin-*) nor
# the archive (archiveplugin-*) plugins. The copy takes the names of every family the build signs
# (the Makefile's PLUGIN_SIGNED_NAMES), and the check compares the published directory with what
# the build directory holds, so a family added to the build and not to the copy fails the build.
#
# Usage:
#   plugin_publish_set.sh publish <bindir> <wiredir> <enterprise-list> <enterprise-src-dir> <name>...
#       <name>...: the public plugins the build signed (log, replication, archive). Each one must be
#       in <bindir>. Copied to <wiredir>/, unless it is enterprise. Every enterprise plugin of
#       <bindir> (named in <enterprise-list>, a directory of <enterprise-src-dir>, or a
#       <name>.manifest.json with "tier": "enterprise") is copied to <wiredir>/enterprise/ with its
#       manifest. <wiredir> is emptied first. Then check runs.
#   plugin_publish_set.sh check <bindir> <wiredir>
#       Every plugin binary of <bindir> (a file with no dot in its name, plugin-licence excepted:
#       one per seat) is in <wiredir>/ or <wiredir>/enterprise/, the same bytes, and every binary
#       published there is one of <bindir>. Each difference is printed.
# Exit 0: the published set is the built set; 1: it is not (or a copy failed); 2: usage error.

usage() { echo "usage: $0 publish <bindir> <wiredir> <enterprise-list> <enterprise-src-dir> <name>... | check <bindir> <wiredir>" >&2; exit 2; }

is_plugin_binary() { # a plugin binary: no extension, not the per-seat licence plugin
	case "$1" in *.*|plugin-licence) return 1;; esac
	return 0
}

check() { # check <bindir> <wiredir>
	c_bin=$1 c_wire=$2 c_bad=0 c_n=0
	[ -d "$c_bin" ] && [ -d "$c_wire" ] || { echo "plugin set check: $c_bin or $c_wire is not a directory" >&2; return 1; }
	for c_f in "$c_bin"/*; do
		[ -f "$c_f" ] || continue
		c_name=$(basename "$c_f")
		is_plugin_binary "$c_name" || continue
		c_n=$((c_n + 1))
		if [ -f "$c_wire/$c_name" ]; then c_pub="$c_wire/$c_name"
		elif [ -f "$c_wire/enterprise/$c_name" ]; then c_pub="$c_wire/enterprise/$c_name"
		else echo "ERROR: $c_name is in $c_bin (a plugin of this build, or a stray file there: a release builds from a clean tree) but NOT published"; c_bad=1; continue; fi
		cmp -s "$c_f" "$c_pub" || { echo "ERROR: published $c_name differs from the one built"; c_bad=1; }
	done
	for c_pub in "$c_wire"/* "$c_wire"/enterprise/*; do
		[ -f "$c_pub" ] || continue
		c_name=$(basename "$c_pub")
		is_plugin_binary "$c_name" || continue
		[ -f "$c_bin/$c_name" ] || { echo "ERROR: published $c_name is not a plugin of this build"; c_bad=1; }
	done
	for c_f in "$c_bin"/*.manifest.json; do # an enterprise plugin's manifest goes with it
		[ -f "$c_f" ] || continue
		c_name=$(basename "$c_f" .manifest.json)
		[ -f "$c_wire/enterprise/$c_name" ] || continue
		cmp -s "$c_f" "$c_wire/enterprise/$c_name.manifest.json" || { echo "ERROR: the manifest of $c_name is not published with it"; c_bad=1; }
	done
	[ "$c_n" -gt 0 ] || { echo "ERROR: no plugin binary in $c_bin"; c_bad=1; }
	if [ "$c_bad" = 0 ]; then echo "Published set = built set ($c_n plugins)"; fi
	return $c_bad
}

publish() { # publish <bindir> <wiredir> <enterprise-list> <enterprise-src-dir> <name>...
	bindir=$1 wiredir=$2 list=$3 esrc=$4; shift 4
	is_enterprise() {
		{ [ -n "$list" ] && grep -qx "$1" "$list" 2>/dev/null; } || { [ -n "$esrc" ] && [ -d "$esrc/$1" ]; } || \
			grep -Eq '"tier"[[:space:]]*:[[:space:]]*"enterprise"' "$bindir/$1.manifest.json" 2>/dev/null
	}
	case "$wiredir" in ''|/|.|..) echo "ERROR: refusing to empty the publish directory '$wiredir'"; return 1;; esac
	rm -rf "$wiredir" && mkdir -p "$wiredir" || return 1
	for name in "$@"; do
		case "$name" in plugin-licence) continue;; *.*) echo "ERROR: plugin name $name has a dot: it would never be published"; return 1;; esac
		is_enterprise "$name" && continue
		[ -f "$bindir/$name" ] || { echo "ERROR: plugin $name was signed by this build but is not in $bindir"; return 1; }
		cp "$bindir/$name" "$wiredir/$name" || return 1
		echo "  published $name"
	done
	for bin in "$bindir"/*; do
		[ -f "$bin" ] || continue
		name=$(basename "$bin")
		is_plugin_binary "$name" && is_enterprise "$name" || continue
		mkdir -p "$wiredir/enterprise" && cp "$bin" "$wiredir/enterprise/$name" || return 1
		if [ -f "$bindir/$name.manifest.json" ]; then cp "$bindir/$name.manifest.json" "$wiredir/enterprise/" || return 1; fi
		echo "  published $name → enterprise/"
	done
	check "$bindir" "$wiredir"
}

cmd=${1:-}; [ -n "$cmd" ] && shift
case "$cmd" in
	publish) [ $# -ge 4 ] || usage; publish "$@";;
	check) [ $# -eq 2 ] || usage; check "$@";;
	*) usage;;
esac
