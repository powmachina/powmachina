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
#
# Two toolkits on purpose. The per-epoch kernels ship as PTX and the driver compiles them on the
# card; a driver takes no PTX newer than its own toolkit writes. Built with 13.4 they carried PTX 9.4,
# and every card on driver 580 refused them ("the provided PTX was compiled with an unsupported
# toolchain") and mined with the generic kernel. So the kernels are compiled to PTX by CUDA 13.0
# (PTX_IMG), the toolkit driver 580 belongs to, and MAX_PTX below is the check.
#
# The plugin itself is NOT built with 13.0: a plugin compiled whole by 13.0.3 hashed wrong on an
# RTX 4080 (Windows, the generic kernel too) though it passed every vector on a PRO 6000. It stays on
# the toolkit it is verified with on cards (IMG), and takes the PTX as plugin/epoch_pack.h.
#
#   STAGE=ptx   only the kernels: writes plugin/epoch_pack.h (run it with CUDA 13.0)
#   STAGE=link  only the plugin, over the plugin/epoch_pack.h that is there
#   (neither)   both: in docker each in its image, without docker both with the local nvcc
set -euo pipefail
cd "$(dirname "$0")/.."
IMG=${IMG:-nvidia/cuda:13.4.3-devel-ubuntu24.04}
PTX_IMG=${PTX_IMG:-nvidia/cuda:13.0.3-devel-ubuntu24.04}
STAGE=${STAGE:-}
MAX_PTX=${MAX_PTX:-9.0}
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
    run() { # run <image> <stage>
        docker run --rm -u "$(id -u):$(id -g)" -v "$PWD:/w" -w /w -e IN_BUILD=1 -e ARCH="$ARCH" -e STAGE="$2" \
            -e EXTRA="${EXTRA:-}" -e OUT="${OUT:-}" -e NVRTC="${NVRTC:-}" -e MAX_PTX="$MAX_PTX" -e HOME=/tmp "$1" plugin/build.sh
    }
    # The NVRTC plugin has no packed kernels: one stage, its own image.
    if [[ "${NVRTC:-}" != 1 && "$STAGE" != link ]]; then run "$PTX_IMG" ptx; fi
    if [[ "$STAGE" != ptx ]]; then run "$IMG" link; fi
    exit 0
fi

NVCC=(nvcc -O3 -std=c++17 $ARCH -shared -Xcompiler -fPIC -cudart static
    ${EXTRA:-} -Xptxas -v -o "bin/${OUT:-libpowm-cuda.so}" plugin/powm_cuda.cu)
if [[ "${NVRTC:-}" == 1 ]]; then
    # NVRTC (the per-epoch kernel) is linked statically like cudart: the plugin still needs only the driver.
    NVCC+=(-DPOWM_NVRTC -lnvrtc_static -lnvrtc-builtins_static -lnvptxcompiler_static)
else
    # The main plugin carries the per-epoch kernels of plugin/epoch_ops.h (src/search_reg.cuh), each
    # compiled to PTX for the oldest architecture the plugin serves and packed into plugin/epoch_pack.h.
    if [[ "$STAGE" != link ]]; then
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
        # Every kernel is there and none is written in a PTX version newer than the oldest driver reads.
        for f in "${ptx[@]}"; do
            v=$(sed -n 's/^\.version \([0-9][0-9]*\.[0-9][0-9]*\)$/\1/p' "$f" 2>/dev/null | head -1)
            [[ -n "$v" ]] || { echo "$f: not compiled, or no .version line" >&2; exit 1; }
            if [[ "$(printf '%s\n%s\n' "$v" "$MAX_PTX" | sort -V | tail -1)" != "$MAX_PTX" ]]; then
                echo "$f is PTX $v, newer than $MAX_PTX: a driver 580 would refuse it — run STAGE=ptx with CUDA 13.0" >&2
                exit 1
            fi
        done
        bin/epoch/pack plugin/epoch_pack.h "${ptx[@]}"
        [[ "$STAGE" == ptx ]] && exit 0
    fi
    [[ -s plugin/epoch_pack.h ]] || { echo "plugin/epoch_pack.h is missing — run STAGE=ptx first" >&2; exit 1; }
    NVCC+=(-DPOWM_EPOCH_PACK)
fi
exec "${NVCC[@]}"
