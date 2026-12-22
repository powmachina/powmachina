#!/usr/bin/env bash
# Packs the HiveOS custom miner. HiveOS takes the miner's name and version from the archive's name,
# so it has to be powmachina-<version>.tar.gz, without another dash.
#
#   hiveos/build.sh <version> <binaries> <runtime> <out>
#
# <binaries>  powmachina-miner, libpowm-cuda.so, libpowm-cuda-pascal.so, libpowm-hip.so
# <runtime>   what hiveos/runtime.sh collected
set -euo pipefail
V=${1:?version} BIN=${2:?binaries} RT=${3:?runtime} OUT=${4:?output directory}
[[ $V =~ ^[0-9A-Za-z._]+$ ]] || { echo "the version must not have a dash" >&2; exit 1; }
HERE=$(cd -- "$(dirname -- "$0")" && pwd)

W=$(mktemp -d); trap 'rm -rf "$W"' EXIT
P=$W/powmachina; mkdir "$P" "$P/lib"
[ -f "$RT/lib/libamdhip64.so.6" ] || { echo "no HIP runtime in $RT" >&2; exit 1; }
for f in powmachina-miner libpowm-cuda.so libpowm-cuda-pascal.so libpowm-hip.so; do
  install -m 755 "$BIN/$f" "$P/$f"
  # Ubuntu 22.04 has glibc 2.35: anything newer does not start there.
  g=$(objdump -T "$P/$f" | grep -oE 'GLIBC_[0-9.]+' | sort -uV | tail -1)
  [ "$(printf '%s\nGLIBC_2.35\n' "$g" | sort -V | tail -1)" = GLIBC_2.35 ] || { echo "$f needs $g" >&2; exit 1; }
done
install -m 644 "$RT"/lib/* "$P/lib/"
cp -r "$RT/licenses" "$P/licenses"
install -m 755 "$HERE"/{h-config.sh,h-run.sh,h-stats.sh,benchmark.sh} "$P/"
install -m 644 "$HERE"/{hive.py,pci.py,detect.py,phone.py,config.example.json} "$HERE/../LICENSE" "$HERE/../NOTICE" "$HERE/README.txt" "$P/"
sed "s/@VERSION@/$V/g" "$HERE/h-manifest.conf" > "$P/h-manifest.conf"
echo "$V" > "$P/VERSION"
(cd "$P" && find . -type f ! -name SHA256SUMS -printf '%P\0' | LC_ALL=C sort -z | xargs -0 sha256sum > "$W/sums" && mv "$W/sums" SHA256SUMS)
find "$P" -type d -exec chmod 755 {} +
mkdir -p "$OUT"
tar -C "$W" --sort=name --owner=0 --group=0 --numeric-owner --mtime='2026-01-01 00:00Z' -c powmachina | gzip -6n > "$OUT/powmachina-$V.tar.gz"
(cd "$OUT" && sha256sum "powmachina-$V.tar.gz")
