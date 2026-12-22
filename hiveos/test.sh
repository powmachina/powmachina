#!/usr/bin/env bash
# Checks a package the way a rig uses it, in a clean Ubuntu 22.04 without a card: it unpacks, takes
# the settings from HiveOS, moves an old kit's finality key with its record, mines on the CPU and
# reports to HiveOS. Before that, test_hive.py checks the launcher with a stub miner. Mining on a card has to be tried on a rig.
#
#   hiveos/test.sh <package.tar.gz> <address> [pool]
set -euo pipefail
python3 "$(dirname -- "$0")/test_hive.py"
PKG=$(realpath "$1") ADDR=$2 POOL=${3:-stratum+tcp://stratum-2.powmachina.com:7699}
docker run --rm --cpus 4 -v "$PKG:/p.tar.gz:ro" -e ADDR="$ADDR" -e POOL="$POOL" ubuntu:22.04 bash -euc '
apt-get -qq update >/dev/null; apt-get -qq install -y python3 ca-certificates >/dev/null 2>&1
mkdir -p /hive/miners/custom; tar -xzf /p.tar.gz -C /hive/miners/custom; cd /hive/miners/custom/powmachina
sha256sum --quiet -c SHA256SUMS; echo "ok: checksums"
for f in libpowm-hip.so libpowm-cuda.so libpowm-cuda-pascal.so; do
  LD_LIBRARY_PATH=$PWD/lib python3 -c "import ctypes,sys; ctypes.CDLL(sys.argv[1])" ./$f; done
LD_LIBRARY_PATH=$PWD/lib python3 -c "import ctypes; ctypes.CDLL(\"libamdhip64.so.6\")"; echo "ok: plugins and the HIP runtime load"
K=$(printf "%064d" 7); echo $K > finality-mainnet-cpu.key; echo "{\"height\":5,\"block\":\"$K\",\"genesis\":\"$K\"}" > finality-mainnet-cpu.key.signed
export CUSTOM_URL=$POOL CUSTOM_TEMPLATE=$ADDR.hivetest CUSTOM_PASS=x WORKER_NAME=hivetest
export CUSTOM_USER_CONFIG="{\"cpu\":true,\"threads\":2,\"gpu\":false}"
. ./h-manifest.conf; . ./h-config.sh; test -s "$CUSTOM_CONFIG_FILENAME"
./h-run.sh > /tmp/run.log 2>&1 & R=$!
for i in $(seq 40); do sleep 2; . ./h-stats.sh; [ "$khs" != 0 ] && break; done
echo "khs=$khs stats=$stats"; tail -5 /tmp/run.log
[ "$(cat /var/lib/powmachina/finality-mainnet-cpu.key)" = "$K" ]; ls /var/lib/powmachina
[ -f /var/lib/powmachina/finality-mainnet-cpu.key.signed ]; [ ! -e finality-mainnet-cpu.key ]; echo "ok: the key moved with its record"
kill $R; wait $R || true; [ "$khs" != 0 ]; echo "ok: mines and reports"'
