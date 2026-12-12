#!/bin/sh
# check_no_enterprise_binaries.sh — fail when a public artifact holds an enterprise plugin binary (#2519).
#
# The official images, packages and release archives are public: they ship the .sig of the
# enterprise plugins (share/plugins), never their binaries, which go to the private signer
# repository only and reach an instance through the back office, by subscription.
#
# Usage:
#   check_no_enterprise_binaries.sh <list> <dir>   scan the files under <dir> (an image root, a
#                                                  package's source tree)
#   check_no_enterprise_binaries.sh <list> -       read file paths on stdin (dpkg-deb -c, rpm -qpl,
#                                                  tar -tzf output)
# <list> holds one enterprise plugin name per line (share/plugins/enterprise-plugins.list, written
# by make plugins-enterprise). A file whose name is one of them, or that name followed by
# .manifest.json, is an enterprise binary or its sidecar: the check fails. <name>.sig is allowed.
# A missing or empty list means a build without the enterprise plugins: nothing to find.
# Exit 0: clean; 1: an enterprise binary found (each one printed); 2: usage error.

list=$1
target=$2
if [ -z "$list" ] || [ -z "$target" ]; then
	echo "usage: $0 <enterprise-plugins.list> <dir|->" >&2
	exit 2
fi
if [ ! -s "$list" ]; then
	echo "check_no_enterprise_binaries: no enterprise plugin list ($list): nothing to check"
	exit 0
fi

paths() {
	if [ "$target" = "-" ]; then
		cat
	else
		find "$target" -xdev \( -path /proc -o -path /sys -o -path /dev \) -prune -o \( -type f -o -type l \) -print 2>/dev/null
	fi
}

whole=1; [ "$target" = "-" ] && whole=0
found=$(paths | awk -v list="$list" -v whole="$whole" '
	BEGIN { while ((getline n < list) > 0) { gsub(/[ \t\r]/, "", n); if (n != "") bad[n] = 1 } }
	{
		p = whole ? $0 : $NF       # on stdin, the path is the last field (dpkg-deb -c, tar -tv)
		sub(/\/$/, "", p)
		b = p; sub(/.*\//, "", b)
		m = b; sub(/\.manifest\.json$/, "", m)
		if ((b in bad) || (m != b && (m in bad))) print p
	}')

if [ -n "$found" ]; then
	echo "ERROR: enterprise plugin binaries in a public artifact ($target):" >&2
	echo "$found" | sed 's/^/  /' >&2
	exit 1
fi
echo "check_no_enterprise_binaries: no enterprise plugin binary in $target ($(grep -c . "$list") names checked)"
exit 0
