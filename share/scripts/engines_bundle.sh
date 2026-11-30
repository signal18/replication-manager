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
# It never fails the init container (the database must start without it): a failure is written to
# the log and to the status file. The fetch is bounded (MAXKB) and keeps FLOORKB free on the volume.
DST="${ENGINES_BUNDLE_DIR:-/bundle}"
MOUNT="@MOUNT@"
MAXKB=524288
FLOORKB=131072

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

# 2. the engines of the tags, fetched once per release
fetched=""
updated=""
for spec in $ENGINES; do
    # <engine>[:<extra package>,...]: the extras are libraries a package needs without declaring them
    e="${spec%%:*}"
    extras=""
    case "$spec" in *:*) extras=$(echo "${spec#*:}" | tr ',' ' ') ;; esac
    so="ha_$e.so"
    pkg="mariadb-plugin-$e"
    if [ -e "$SRC/$so" ]; then
        fetched="$fetched $e(image)"
        continue
    fi
    if [ -f "$DST/plugin/$so" ] && [ ! -L "$DST/plugin/$so" ] && [ "$(cat "$DST/$e.release" 2>/dev/null)" = "$RELEASE" ]; then
        fetched="$fetched $e"
        continue
    fi
    free=$(df -Pk "$DST" | awk 'NR==2 {print $4}')
    [ -n "$free" ] && [ "$free" -ge $((MAXKB + FLOORKB)) ] || fail "$DST has ${free:-unknown} KB free, $((MAXKB + FLOORKB)) needed to fetch $pkg"
    rm -rf "$DST/.work" && mkdir -p "$DST/.work/debs/partial" "$DST/.work/root" || fail "cannot make $DST/.work"
    if [ -z "$updated" ]; then
        apt-get update -qq >/dev/null 2>&1 || fail "apt-get update failed: no network to the MariaDB and distribution repositories"
        updated=1
    fi
    # only the packages the image lacks are downloaded: the engine, its libraries and the extras.
    # Unpinned: an engine's version need not be the server's (TidesDB: <release>-<engine version>),
    # and the image's repository is its release's own; the exact match is checked just below.
    # shellcheck disable=SC2086
    apt-get install -y -qq --download-only --no-install-recommends -o Dir::Cache::archives="$DST/.work/debs" "$pkg" $extras >/dev/null 2>&1 ||
        fail "cannot download $pkg${extras:+ $extras} for $RELEASE"
    deb=""
    for d in "$DST"/.work/debs/"${pkg}"_*.deb; do [ -f "$d" ] && deb="$d"; done
    [ -n "$deb" ] || fail "$pkg was not downloaded"
    # one rule for every engine: the package must be built for this exact server release
    depends=$(dpkg-deb -f "$deb" Depends 2>/dev/null)
    case "$depends" in
    *"mariadb-server (= $RELEASE)"*) ;;
    *) fail "$pkg is not built for $RELEASE (it depends on: $depends)" ;;
    esac
    kb=$(du -sk "$DST/.work/debs" | awk '{print $1}')
    [ "$kb" -le "$MAXKB" ] || fail "$pkg and its libraries take $kb KB, over $MAXKB"
    for deb in "$DST"/.work/debs/*.deb; do
        dpkg-deb -x "$deb" "$DST/.work/root" || fail "cannot unpack $(basename "$deb")"
    done
    [ -f "$DST/.work/root$SRC/$so" ] || fail "$pkg for $RELEASE holds no $so"
    cp "$DST/.work/root$SRC/$so" "$DST/plugin/.$so.new" && mv -f "$DST/plugin/.$so.new" "$DST/plugin/$so" || fail "cannot install $so"
    # the libraries the engine's packages brought (the image's own are never shadowed: only
    # libraries the image lacks were downloaded)
    for libdir in "$DST"/.work/root/usr/lib/*-linux-gnu "$DST"/.work/root/lib/*-linux-gnu "$DST"/.work/root/usr/lib64; do
        [ -d "$libdir" ] || continue
        find "$libdir" -maxdepth 1 \( -type f -o -type l \) -name 'lib*.so*' -exec cp -P {} "$DST/lib/" \; || fail "cannot copy the libraries of $pkg"
    done
    echo "$RELEASE" >"$DST/$e.release"
    rm -rf "$DST/.work"
    fetched="$fetched $e"
    say "$so fetched for $RELEASE"
done

status "ok $RELEASE$fetched"
say "ok $RELEASE$fetched (mounted at $MOUNT)"
exit 0
