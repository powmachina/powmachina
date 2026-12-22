#!/usr/bin/env bash
# Collects the HIP runtime for the HiveOS package: AMD's own packages (ROCm 6.4.3) and the Ubuntu
# 22.04 libraries they need. Every package is pinned by its hash in runtime.sha256.
#
#   hiveos/runtime.sh <out>
set -euo pipefail
OUT=${1:?output directory} HERE=$(cd -- "$(dirname -- "$0")" && pwd)
W=$(mktemp -d); trap 'rm -rf "$W"' EXIT
mkdir -p "$W/deb" "$W/root" "$OUT/lib" "$OUT/licenses/runtime"
pids=()
while read -r _ f; do
  case $f in
    *60403*) n=${f%%_*}; url=https://repo.radeon.com/rocm/apt/6.4.3/pool/main/${n:0:1}/$n/$f ;;
    *) url=https://launchpad.net/ubuntu/+archive/primary/+files/$f ;;
  esac
  curl -fsSL --retry 5 --retry-all-errors -o "$W/deb/$f" "$url" & pids+=($!)
done < "$HERE/runtime.sha256"
for p in "${pids[@]}"; do wait "$p"; done
(cd "$W/deb" && sha256sum --quiet -c "$HERE/runtime.sha256")
for d in "$W"/deb/*.deb; do dpkg-deb -x "$d" "$W/root"; done
for l in libamd_comgr.so.3 libamdhip64.so.6 libhiprtc.so.6 libhsa-runtime64.so.1 librocprofiler-register.so.0 \
         libdrm.so.2 libdrm_amdgpu.so.1 libelf.so.1 libgcc_s.so.1 libnuma.so.1 libstdc++.so.6 libz.so.1 libzstd.so.1; do
  s=$(find "$W/root" -name "$l" | head -1); [ -n "$s" ] || { echo "$l is in no package" >&2; exit 1; }
  install -m 644 "$(realpath "$s")" "$OUT/lib/$l"
done
while IFS= read -r -d '' f; do
  p=${f#"$W/root/"}; n=$(basename "$(dirname "$p")")
  install -m 644 "$f" "$OUT/licenses/runtime/$n-$(basename "$p")"
done < <(find "$W/root" \( -type f -o -type l \) \( -iname 'copyright' -o -iname 'LICENSE*' \) -exec test -e {} \; -print0)
# amd_comgr has LLVM and the device libraries linked in; their licenses come in other AMD packages.
install -m 644 "$HERE"/licenses/* "$OUT/licenses/runtime/"
