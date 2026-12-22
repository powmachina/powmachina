#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
umask 077
exec 9>.gpu.lock
flock -n 9 || { echo 'Mining or benchmarking is already running.' >&2; exit 1; }
exec python3 ./hive.py run
