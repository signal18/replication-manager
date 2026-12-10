#!/bin/sh
# The plugin-signer branch whose source/ the enterprise plugins of this checkout build from. Prints the
# branch name on stdout; with --why, the branch and the reason it was picked ("<branch>: <reason>").
#
# Decided by ancestry, never by the checkout's branch name alone, because a deploy checkout is often
# a detached HEAD or a local merge commit on top of a release line (a GUI branch merged with
# origin/release/4.0.1), and such a checkout must still build the release line's plugin source:
#   1. on a branch release/X: release/X;
#   2. a commit of origin/develop that no release line holds (on develop, or a detached develop
#      commit): main, even once a release line is merged back into develop;
#   3. the newest release line origin/release/X that the checkout contains (merge-base --is-ancestor
#      origin/release/X HEAD): release/X, whatever is merged on top of it;
#   4. a commit inside a release line, behind its tip (a deploy of an older commit): the release
#      line whose remote branch contains it;
#   5. otherwise main (develop, 3.1, the nightly), with the reason said.
# The Makefile falls back to main when the signer has no such branch, and says so.
# A checkout owned by another user (a container building a bind-mounted tree as root) is read
# with safe.directory set for it: without it git refuses every command and the answer was main.

why=0
[ "$1" = "--why" ] && why=1
top=$(git -c safe.directory='*' rev-parse --show-toplevel 2>/dev/null)
g() { git -c safe.directory="${top:-*}" "$@"; }

say() {
	if [ "$why" = 1 ]; then
		echo "$1: $2"
	else
		echo "$1"
	fi
	exit 0
}

if [ -z "$top" ]; then
	say main "not a git checkout"
fi

b=$(g rev-parse --abbrev-ref HEAD 2>/dev/null)
case "$b" in
release/*) say "$b" "the checkout is on branch $b" ;;
esac

release_lines=$(g for-each-ref --format='%(refname:short)' 'refs/remotes/origin/release/*' 2>/dev/null | sed 's#^origin/##' | sort -t/ -k2 -V -r)

# a develop commit that no release line holds (a release tip merged back into develop is still
# the release line's commit)
if g rev-parse --verify --quiet origin/develop >/dev/null && g merge-base --is-ancestor HEAD origin/develop 2>/dev/null; then
	inrelease=""
	for r in $release_lines; do
		if g merge-base --is-ancestor HEAD "origin/$r" 2>/dev/null; then
			inrelease=$r
			break
		fi
	done
	if [ -z "$inrelease" ]; then
		say main "the checkout is a commit of origin/develop"
	fi
fi

# the release lines the checkout contains, newest first
for r in $release_lines; do
	if g merge-base --is-ancestor "origin/$r" HEAD 2>/dev/null; then
		say "$r" "the checkout contains origin/$r"
	fi
done

if [ "$b" = "HEAD" ]; then
	r=$(g branch -r --contains HEAD --format='%(refname:short)' 2>/dev/null | sed -n 's#^origin/##p' | grep '^release/' | sort -t/ -k2 -V -r | head -1)
	if [ -n "$r" ]; then
		say "$r" "the detached commit is on origin/$r"
	fi
	say main "the detached commit is on no release line"
fi
say main "branch ${b:-unknown} contains no release line"
