#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
exec 9>.gpu.lock
flock -n 9 || { echo 'Stop mining before benchmarking.' >&2; exit 1; }
exec python3 ./hive.py benchmark "${1:-all}" "${2:-60}" "${3:-0}"
