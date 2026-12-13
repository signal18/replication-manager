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
	bindir=$1 wiredir=$2 bad=0 n=0
	[ -d "$bindir" ] && [ -d "$wiredir" ] || { echo "plugin set check: $bindir or $wiredir is not a directory" >&2; return 1; }
	for bin in "$bindir"/*; do
		[ -f "$bin" ] || continue
		name=$(basename "$bin")
		is_plugin_binary "$name" || continue
		n=$((n + 1))
		if [ -f "$wiredir/$name" ]; then pub="$wiredir/$name"
		elif [ -f "$wiredir/enterprise/$name" ]; then pub="$wiredir/enterprise/$name"
		else echo "ERROR: plugin $name built and signed but NOT published"; bad=1; continue; fi
		cmp -s "$bin" "$pub" || { echo "ERROR: published $name differs from the one built"; bad=1; }
	done
	for pub in "$wiredir"/* "$wiredir"/enterprise/*; do
		[ -f "$pub" ] || continue
		name=$(basename "$pub")
		is_plugin_binary "$name" || continue
		[ -f "$bindir/$name" ] || { echo "ERROR: published $name is not a plugin of this build"; bad=1; }
	done
	[ "$n" -gt 0 ] || { echo "ERROR: no plugin binary in $bindir"; bad=1; }
	if [ "$bad" = 0 ]; then echo "Published set = built set ($n plugins)"; fi
	return $bad
}

publish() { # publish <bindir> <wiredir> <enterprise-list> <enterprise-src-dir> <name>...
	bindir=$1 wiredir=$2 list=$3 esrc=$4; shift 4
	is_enterprise() {
		{ [ -n "$list" ] && grep -qx "$1" "$list" 2>/dev/null; } || { [ -n "$esrc" ] && [ -d "$esrc/$1" ]; } || \
			grep -Eq '"tier"[[:space:]]*:[[:space:]]*"enterprise"' "$bindir/$1.manifest.json" 2>/dev/null
	}
	rm -rf "$wiredir" && mkdir -p "$wiredir" || return 1
	for name in "$@"; do
		is_plugin_binary "$name" || continue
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
