#!/bin/sh
# Before the files of the previous package are replaced: keep the detached .sig a licence package
# (license-pull of an air-gapped seat) wrote into the package's plugin directory. Releases before
# 3.1.55 / 4.0.3 put them there, and the upgrade removes them with the previous package's files:
# every seat plugin would then be refused. From 3.1.55 / 4.0.3 on, repman reads them from the
# datadir (licence-sigs), where license-pull now writes them. A .sig already there is kept.
src=/usr/share/replication-manager/plugins
dst=/var/lib/replication-manager/licence-sigs
if [ -d "$src" ] && [ -d /var/lib/replication-manager ] && ls "$src"/*.sig >/dev/null 2>&1; then
    mkdir -p "$dst"
    for f in "$src"/*.sig; do
        [ -e "$dst/$(basename "$f")" ] || cp -p "$f" "$dst/"
    done
    chown -R repman:repman "$dst" 2>/dev/null || true
fi
exit 0
