#!/bin/bash

# exit on error
set -e

nobuild=0
if [ "$1" != "" ]; then
  if [ "$1" = "--no-build" ]; then
    nobuild=1
  fi
fi

echo "# Getting branch info"
git status -bs

builddir="$(pwd)"/build
mkdir -p "$builddir"/binaries "$builddir"/package "$builddir"/tar "$builddir"/release

version=$(git describe --tag --abbrev=4 | sed 's/^[vV]//')
case "$version" in
  [0-9]*) ;;
  *)
    echo "ERROR: version '$version' does not start with a digit (bad tag name?); refusing to package" >&2
    exit 1
    ;;
esac
head=$(git rev-parse --short HEAD)
epoch=$(date +%s)
release=1
description="Replication Manager for MariaDB and MySQL"
maintainer="info@signal18.io"
license="GPLv3"
architecture=${architecture:-amd64}

if [ $nobuild -eq 0 ]; then
  echo "# Building for $architecture"
  ARCH=$architecture make
fi

export version

echo "# Cleaning up previous builds"
rm -rf "$builddir"/package/* "$builddir"/tar/* "$builddir"/release/*
mkdir -p "$builddir"/package/usr/bin

echo "# Building packages"
for type in deb rpm; do
  for config in client osc prov arbitrator; do
    nfpm pkg --packager $type --config nfpm/$config.yaml --target build/release/
  done
done

# The packages are public: the .sig of the enterprise plugins, never their binaries (#2519).
# Their content is share/ and build/binaries (nfpm/*.yaml); the built packages are listed too.
echo "# Checking the packages hold no enterprise plugin binary"
list=share/plugins/enterprise-plugins.list
req=""
[ "${PLUGIN_ENTERPRISE:-OFF}" = "ON" ] && req=--require
sh share/scripts/check_no_enterprise_binaries.sh $req "$list" share
sh share/scripts/check_no_enterprise_binaries.sh $req "$list" build/binaries
for pkg in build/release/*.deb; do
  [ -f "$pkg" ] || continue
  if command -v dpkg-deb >/dev/null 2>&1; then
    dpkg-deb -c "$pkg" | sh share/scripts/check_no_enterprise_binaries.sh $req "$list" -
  else
    echo "WARNING: no dpkg-deb on this host: $pkg not listed (its content, share/ and build/binaries, was checked)"
  fi
done
for pkg in build/release/*.rpm; do
  [ -f "$pkg" ] || continue
  if command -v rpm >/dev/null 2>&1; then
    rpm -qpl "$pkg" 2>/dev/null | sh share/scripts/check_no_enterprise_binaries.sh $req "$list" -
  else
    echo "WARNING: no rpm on this host: $pkg not listed (its content, share/ and build/binaries, was checked)"
  fi
done

echo "# Build complete"
rm -rf "$builddir"/package/
