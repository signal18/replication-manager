#!/bin/sh
# Builds the engines bundle of a MariaDB database container (prov-db-docker-engines-bundle).
#
# Runs as root inside the database's own official image (mariadb, or MariaDB's DuckDB image), so
# the packages are those of the exact server release, with the destination volume mounted at
# /bundle and the engines the server's db tags ask for in ENGINES (s3, duckdb). The official images
# do not ship ha_s3.so (mariadb-plugin-s3, which needs libcurl) nor, except MariaDB's DuckDB image,
# ha_duckdb.so (mariadb-plugin-duckdb, which needs libatomic). Layout of /bundle, which the database
# container mounts read-only at @MOUNT@:
#   plugin/       every plugin of the image (symbolic links), and each engine fetched: the server's
#                 plugin_dir. The links are made first and always, so a failed fetch never leaves the
#                 server without its standard plugins: only the missing engine is missing
#   lib/          the libraries the engines need that the image lacks (LD_LIBRARY_PATH)
# ENGINES is a list of <engine>[:<extra package>,...]: the package is mariadb-plugin-<engine>, the
# library ha_<engine>.so, the extras the libraries a package needs without declaring them. The
# package is fetched unpinned (an engine's version may differ from the server's) and kept only if
# it depends on mariadb-server (= <the image's release>): never a package of another release.
#   <engine>.release  the server release the engine was fetched for: a recreate with the same
#                 release fetches nothing and needs no network
#   status        "ok <release> <engines>" or "failed <reason>"
#   columnstore/root  ColumnStore (engine columnstore, the mcs tag): the whole unpacked package with
#                 the tools and libraries the image lacks, and CMAPI (not in the repositories after
#                 11.8.8: CMAPI_PACKAGE_URL, checked against CMAPI_PACKAGE_SHA256), which the
#                 database container's ColumnStore entrypoint links into place at each start
#                 (share/scripts/columnstore_entrypoint.sh). Bounded by TREEKB.
# It never fails the init container (the database must start without it): a failure is written to
# the log and to the status file. The fetch is bounded (MAXKB) and keeps FLOORKB free on the volume.
DST="${ENGINES_BUNDLE_DIR:-/bundle}"
MOUNT="@MOUNT@"
MAXKB=524288
FLOORKB=131072
# ColumnStore's unpacked tree (CMAPI alone is 330 MB unpacked)
TREEKB=1048576

say() { echo "engines bundle: $*" >&2; }
status() { printf '%s\n' "$*" >"$DST/status" 2>/dev/null; }
fail() {
    say "$*"
    status "failed $*"
    rm -rf "$DST/.work" 2>/dev/null
    exit 0
}

[ -d "$DST" ] && [ -w "$DST" ] || fail "$DST is not a writable mount"

# the image's own plugin directory and release
SRC=/usr/lib/mysql/plugin
for d in ${ENGINES_PLUGIN_SRC:-} /usr/lib/mysql/plugin /usr/lib64/mysql/plugin /usr/lib/mariadb/plugin; do
    [ -d "$d" ] && SRC="$d" && break
done
RELEASE=$(dpkg-query -W -f='${Version}' mariadb-server 2>/dev/null || dpkg-query -W -f='${Version}' mariadb-server-core 2>/dev/null)
[ -n "$RELEASE" ] || fail "no mariadb-server package in the image: not an official MariaDB image"

# 1. always: every plugin of the image, linked
mkdir -p "$DST/plugin" "$DST/lib" || fail "cannot make $DST/plugin"
for f in "$SRC"/*; do
    [ -e "$f" ] || continue
    n=$(basename "$f")
    # an engine fetched earlier is a real file: kept unless the image now ships it itself
    if [ -f "$DST/plugin/$n" ] && [ ! -L "$DST/plugin/$n" ]; then
        rm -f "$DST/plugin/$n"
    fi
    ln -sfn "$f" "$DST/plugin/$n" || fail "cannot link $n"
done

# 2. the engines of the tags, fetched once per release. An engine that cannot be fetched is
# recorded (its reason in the status) and the next one is fetched: one engine missing from the
# release's repository never keeps the others from the server (dev4-dwh 30/11: no DuckDB package
# for 13.0.2 kept RocksDB out).
fetched=""
failed=""
updated=""
updwarn=""
efail() {
    say "$e: $*"
    failed="$failed; $e: $*"
    rm -rf "$DST/.work" 2>/dev/null
    return 1
}
fetch_engine() {
    spec="$1"
    # <engine>[:<extra package>,...]: the extras are libraries a package needs without declaring them
    e="${spec%%:*}"
    extras=""
    case "$spec" in *:*) extras=$(echo "${spec#*:}" | tr ',' ' ') ;; esac
    so="ha_$e.so"
    pkg="mariadb-plugin-$e"
    if [ -e "$SRC/$so" ]; then
        fetched="$fetched $e(image)"
        return 0
    fi
    if [ -f "$DST/plugin/$so" ] && [ ! -L "$DST/plugin/$so" ] && [ "$(cat "$DST/$e.release" 2>/dev/null)" = "$RELEASE" ] &&
        { [ "$e" != columnstore ] || [ -x "$DST/columnstore/root/usr/bin/PrimProc" ]; }; then
        fetched="$fetched $e"
        return 0
    fi
    need=$((MAXKB + FLOORKB))
    if [ "$e" = columnstore ]; then
        # the tree kept, a previous one replaced only once the new one is complete
        need=$((need + 2 * TREEKB))
    fi
    free=$(df -Pk "$DST" | awk 'NR==2 {print $4}')
    [ -n "$free" ] && [ "$free" -ge "$need" ] || { efail "$DST has ${free:-unknown} KB free, $need needed to fetch $pkg"; return 1; }
    rm -rf "$DST/.work" && mkdir -p "$DST/.work/debs/partial" "$DST/.work/root" || { efail "cannot make $DST/.work"; return 1; }
    if [ -z "$updated" ]; then
        # apt-get update exits 0 when an index could not be fetched: its first warning is kept and
        # given as the reason of a download that then fails (no network: every engine says why)
        upd=$(apt-get update 2>&1) || fail "apt-get update failed: no network to the MariaDB and distribution repositories"
        updwarn=$(printf '%s\n' "$upd" | grep -m1 -E 'Failed to fetch|resolv' | cut -c1-200)
        updated=1
    fi
    # only the packages the image lacks are downloaded: the engine, its libraries and the extras.
    # Unpinned: an engine's version need not be the server's (TidesDB: <release>-<engine version>),
    # and the image's repository is its release's own; the exact match is checked just below.
    # shellcheck disable=SC2086
    apt-get install -y -qq --download-only --no-install-recommends -o Dir::Cache::archives="$DST/.work/debs" "$pkg" $extras >/dev/null 2>&1 ||
        { efail "cannot download $pkg${extras:+ $extras} for $RELEASE${updwarn:+ (apt-get update: $updwarn)}"; return 1; }
    deb=""
    for d in "$DST"/.work/debs/"${pkg}"_*.deb; do [ -f "$d" ] && deb="$d"; done
    [ -n "$deb" ] || { efail "$pkg was not downloaded"; return 1; }
    # one rule for every engine: the package must be built for this exact server release
    depends=$(dpkg-deb -f "$deb" Depends 2>/dev/null)
    case "$depends" in
    *"mariadb-server (= $RELEASE)"*) ;;
    *) efail "$pkg is not built for $RELEASE (it depends on: $depends)"; return 1 ;;
    esac
    if [ "$e" = columnstore ]; then
        # CMAPI, ColumnStore's cluster manager: no longer in MariaDB's repositories after 11.8.8, a
        # pinned package checked against its SHA256 (apt's own downloader, its proxy settings)
        [ -n "${CMAPI_PACKAGE_URL:-}" ] && [ -n "${CMAPI_PACKAGE_SHA256:-}" ] || { efail "no CMAPI package given"; return 1; }
        "${APT_HELPER:-/usr/lib/apt/apt-helper}" download-file "$CMAPI_PACKAGE_URL" "$DST/.work/debs/mariadb-columnstore-cmapi_pinned_amd64.deb" "SHA256:$CMAPI_PACKAGE_SHA256" >/dev/null 2>&1 ||
            { efail "cannot download CMAPI ($CMAPI_PACKAGE_URL) or its SHA256 differs"; return 1; }
    fi
    kb=$(du -sk "$DST/.work/debs" | awk '{print $1}')
    [ "$kb" -le "$MAXKB" ] || { efail "$pkg and its libraries take $kb KB, over $MAXKB"; return 1; }
    for deb in "$DST"/.work/debs/*.deb; do
        dpkg-deb -x "$deb" "$DST/.work/root" || { efail "cannot unpack $(basename "$deb")"; return 1; }
    done
    [ -f "$DST/.work/root$SRC/$so" ] || { efail "$pkg for $RELEASE holds no $so"; return 1; }
    # the engine's library, and the package's other plugin libraries the image lacks (ColumnStore's
    # UDF libraries)
    for f in "$DST/.work/root$SRC"/*.so; do
        n=$(basename "$f")
        [ "$n" = "$so" ] || [ ! -e "$SRC/$n" ] || continue
        cp "$f" "$DST/plugin/.$n.new" && mv -f "$DST/plugin/.$n.new" "$DST/plugin/$n" || { efail "cannot install $n"; return 1; }
    done
    # the libraries the engine's packages brought (the image's own are never shadowed: only
    # libraries the image lacks were downloaded)
    for libdir in "$DST"/.work/root/usr/lib/*-linux-gnu "$DST"/.work/root/lib/*-linux-gnu "$DST"/.work/root/usr/lib64; do
        [ -d "$libdir" ] || continue
        find "$libdir" -maxdepth 1 \( -type f -o -type l \) -name 'lib*.so*' -exec cp -P {} "$DST/lib/" \; || { efail "cannot copy the libraries of $pkg"; return 1; }
    done
    if [ "$e" = columnstore ]; then
        tkb=$(du -sk "$DST/.work/root" | awk '{print $1}')
        [ "$tkb" -le "$TREEKB" ] || { efail "ColumnStore unpacked takes $tkb KB, over $TREEKB"; return 1; }
        [ -x "$DST/.work/root/usr/bin/PrimProc" ] && [ -d "$DST/.work/root/usr/share/columnstore/cmapi" ] ||
            { efail "$pkg and CMAPI unpacked hold no PrimProc or no CMAPI"; return 1; }
        rm -rf "$DST/columnstore.old"
        if [ -d "$DST/columnstore" ]; then
            mv "$DST/columnstore" "$DST/columnstore.old" || { efail "cannot replace $DST/columnstore"; return 1; }
        fi
        mkdir -p "$DST/columnstore" && mv "$DST/.work/root" "$DST/columnstore/root" || { efail "cannot keep ColumnStore's tree"; return 1; }
        rm -rf "$DST/columnstore.old"
    fi
    echo "$RELEASE" >"$DST/$e.release"
    rm -rf "$DST/.work"
    fetched="$fetched $e"
    say "$so fetched for $RELEASE"
    return 0
}
for spec in $ENGINES; do
    fetch_engine "$spec" || true
done

# the status: "ok <release> <engines>", or "failed <engine>: <reason>[; ...]; ok <release> <engines>"
if [ -n "$failed" ]; then
    status "failed ${failed#; }; ok $RELEASE$fetched"
    say "failed ${failed#; }; ok $RELEASE$fetched (mounted at $MOUNT)"
else
    status "ok $RELEASE$fetched"
    say "ok $RELEASE$fetched (mounted at $MOUNT)"
fi
exit 0
