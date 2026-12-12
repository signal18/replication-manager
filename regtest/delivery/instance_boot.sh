#!/bin/bash
# replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
# Copyright 2017-2026 SIGNAL18 CLOUD SAS
# This source code is licensed under the GNU General Public License, version 3.
#
# instance_boot.sh: the start command of an instance under test of the delivery end-to-end
# test (#2522). It runs inside the app container the development repman provisions, as the
# app's command: the driver passes it in the DLV_BOOT variable (base64) and the container runs
#   bash -c 'printenv DLV_BOOT | base64 -d > /tmp/dlv_boot.sh && exec bash /tmp/dlv_boot.sh'
#
# Variables (app deployment variables):
#   DLV_MODE       image: the container image IS the official artifact (repman already installed)
#                  package: install the official deb or rpm first (DLV_PKG_URLS), then start it
#   DLV_PKG_URLS   package mode: the package URLs, space separated (client first, then server)
#   DLV_DOWNLOAD_TOKEN  package mode, optional secret: a GitLab token for private package URLs
#   DLV_ETC_B64    secret: base64 of a tar.gz of /etc/replication-manager (config.toml with the
#                  instance's git tokens and API login, cluster.d/)
# Nothing secret is printed: the tar is written straight to disk.
set -u
log() { echo "dlv-boot: $*" >&2; }

if [ "${DLV_MODE:-image}" = package ]; then
    tmp=$(mktemp -d)
    if command -v apt-get >/dev/null; then
        export DEBIAN_FRONTEND=noninteractive
        apt-get update -qq && apt-get install -y -qq ca-certificates curl >/dev/null || { log "apt-get failed"; sleep 600; exit 1; }
    elif command -v dnf >/dev/null; then
        dnf -q -y install ca-certificates curl-minimal >/dev/null 2>&1 || true
    fi
    files=()
    for u in ${DLV_PKG_URLS:-}; do
        f="$tmp/$(basename "${u%%\?*}")"
        if [ -n "${DLV_DOWNLOAD_TOKEN:-}" ]; then
            curl -fsSL -H "PRIVATE-TOKEN: $DLV_DOWNLOAD_TOKEN" -o "$f" "$u"
        else
            curl -fsSL -o "$f" "$u"
        fi || { log "download failed: $u"; sleep 600; exit 1; }
        files+=("$f")
    done
    log "installing ${files[*]##*/}"
    case "${files[0]}" in
        *.deb) apt-get install -y -qq "${files[@]}" >/dev/null ;;
        *.rpm) dnf -q -y install "${files[@]}" >/dev/null ;;
    esac || { log "package install failed"; sleep 600; exit 1; }
fi

mkdir -p /etc/replication-manager /var/lib/replication-manager
printenv DLV_ETC_B64 | base64 -d | tar xzf - -C /etc/replication-manager || { log "no configuration"; sleep 600; exit 1; }
chmod 600 /etc/replication-manager/config.toml
bin=$(command -v replication-manager-pro || command -v replication-manager)
log "starting $($bin version 2>/dev/null | head -1)"
exec "$bin" monitor --http-server --config=/etc/replication-manager/config.toml
