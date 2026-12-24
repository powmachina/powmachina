#!/bin/bash
# Builds libpowm-cuda.so — in a container by default (the machines have no nvcc and we do not touch
# their configuration), or with the local nvcc when there is one and you ask for it, or when there is
# no docker:
#
#   plugin/build.sh                 # in nvidia/cuda (needs docker)
#   NO_DOCKER=1 plugin/build.sh     # the local nvcc (CUDA 13), same flags
#
# The Pascal/Volta plugin (sm_61, sm_70) needs CUDA 12 and NVRTC=1 — the per-epoch kernel, which
# wants at least 12.8 (cudaLibraryLoadData). Built on Ubuntu 22.04: static NVRTC linked on 24.04
# asks for glibc 2.38, on 22.04 for 2.34 like the plugin always did. As .github/workflows/release.yml:
#
#   NVRTC=1 OUT=libpowm-cuda-pascal.so IMG=nvidia/cuda:12.9.1-devel-ubuntu22.04 \
#   ARCH="-gencode arch=compute_60,code=sm_60 -gencode arch=compute_61,code=sm_61 \
#         -gencode arch=compute_70,code=sm_70 -gencode arch=compute_61,code=compute_61" plugin/build.sh
#
# Either way, check the result against the test vectors before mining with it (README).
# cudart is linked statically — the plugin only needs the driver (libcuda.so, CUDA 13 → driver >= 580).
# Architectures: Turing (sm_75) through Blackwell (sm_120) + PTX for future cards.
set -euo pipefail
cd "$(dirname "$0")/.."
IMG=${IMG:-nvidia/cuda:13.4.3-devel-ubuntu24.04}
ARCH=${ARCH:-"-gencode arch=compute_75,code=sm_75 -gencode arch=compute_80,code=sm_80 \
 -gencode arch=compute_86,code=sm_86 -gencode arch=compute_89,code=sm_89 \
 -gencode arch=compute_90,code=sm_90 -gencode arch=compute_120,code=sm_120 \
 -gencode arch=compute_120,code=compute_120"}
mkdir -p bin
if [[ "${IN_BUILD:-}" != 1 ]]; then
    if [[ "${NO_DOCKER:-}" == 1 ]] || ! command -v docker >/dev/null 2>&1; then
        command -v nvcc >/dev/null 2>&1 || { echo "no docker and no nvcc — install one of them" >&2; exit 1; }
        IN_BUILD=1 exec "$0"
    fi
    exec docker run --rm -u "$(id -u):$(id -g)" -v "$PWD:/w" -w /w -e IN_BUILD=1 -e ARCH="$ARCH" \
        -e EXTRA="${EXTRA:-}" -e OUT="${OUT:-}" -e NVRTC="${NVRTC:-}" -e HOME=/tmp "$IMG" plugin/build.sh
fi

NVCC=(nvcc -O3 -std=c++17 $ARCH -shared -Xcompiler -fPIC -cudart static
    ${EXTRA:-} -Xptxas -v -o "bin/${OUT:-libpowm-cuda.so}" plugin/powm_cuda.cu)
if [[ "${NVRTC:-}" == 1 ]]; then
    # NVRTC (the per-epoch kernel) is linked statically like cudart: the plugin still needs only the driver.
    NVCC+=(-DPOWM_NVRTC -lnvrtc_static -lnvrtc-builtins_static -lnvptxcompiler_static)
else
    # The main plugin: the per-epoch kernels of plugin/epoch_ops.h (src/search_reg.cuh), each compiled to
    # PTX for the oldest architecture the plugin serves and packed into plugin/epoch_pack.h.
    n=$(sed -n 's/^#define PMC_EPOCH_COUNT //p' plugin/epoch_ops.h)
    rm -rf bin/epoch && mkdir -p bin/epoch
    g++ -O2 -std=c++17 -o bin/epoch/pack tools/pack.cpp
    ptx=()
    for ((e = 0; e < n; e++)); do
        nvcc -O3 -std=c++17 -ptx -arch=compute_75 -DMH_EPOCH_INDEX=$e -o bin/epoch/e$e.ptx plugin/epoch_kernel.cu &
        ptx+=(bin/epoch/e$e.ptx)
        (( (e + 1) % $(nproc) == 0 )) && wait
    done
    wait
    bin/epoch/pack plugin/epoch_pack.h "${ptx[@]}"
    NVCC+=(-DPOWM_EPOCH_PACK)
fi
exec "${NVCC[@]}"
