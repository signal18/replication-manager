#!/bin/sh
# The plugin-signer branch whose source/ the enterprise plugins of this checkout build from: the
# checkout's own release line (release/X) when it is on one, main otherwise. A detached checkout (a
# deploy checks out a commit) takes the release line whose remote branch contains the commit,
# unless develop contains it too (a develop commit stays on main). The Makefile falls back to main
# when the signer has no such branch. Prints the branch name.
b=$(git rev-parse --abbrev-ref HEAD 2>/dev/null)
if [ -z "$b" ] || [ "$b" = "HEAD" ]; then
	if git rev-parse --verify --quiet origin/develop >/dev/null && git merge-base --is-ancestor HEAD origin/develop 2>/dev/null; then
		echo main
		exit 0
	fi
	b=$(git branch -r --contains HEAD --format='%(refname:short)' 2>/dev/null | sed -n 's#^origin/##p' | grep '^release/' | sort | head -1)
fi
case "$b" in
release/*) echo "$b" ;;
*) echo main ;;
esac
