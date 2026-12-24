// The search kernels of the GPU plugins — shared by the CUDA plugin (plugin/powm_cuda.cu) and the HIP
// plugin (hip/kernels.hip), so both cards run the very same code around mhf::hash_lane_g.
#pragma once
#include <stdint.h>

#include "compat.cuh"
#include "mh1.cuh"
#include "mh1_fast.cuh"

extern __shared__ uint32_t pmc_smix[];

#define PMC_MAX_HITS 64

// The hash is less than or equal to the target (both big-endian) — a mirror of mh.MeetsTarget.
__device__ __forceinline__ bool pmc_meets(const uint8_t h[32], const uint8_t *target) {
#pragma unroll
    for (int i = 0; i < 32; i++) {
        if (h[i] < target[i]) return true;
        if (h[i] > target[i]) return false;
    }
    return true;
}

MH_KERNEL MH_SEARCH_BOUNDS void k_search(const uint8_t *header, const uint8_t *target, uint64_t start,
                         uint32_t per_thread, const uint32_t *dag, MhFastMod items,
                         uint64_t *hits, uint32_t *count) {
    __shared__ uint32_t sh_header[20];
    __shared__ uint8_t sh_target[32];
    if (threadIdx.x < 20) sh_header[threadIdx.x] = mh_get_u32le(header + threadIdx.x * 4);
    if (threadIdx.x < 32) sh_target[threadIdx.x] = target[threadIdx.x];
    __syncthreads();
    uint32_t hdr[20];
#pragma unroll
    for (int i = 0; i < 20; i++) hdr[i] = sh_header[i];
    uint64_t tid = (uint64_t)blockIdx.x * blockDim.x + threadIdx.x;
    uint64_t total = (uint64_t)gridDim.x * blockDim.x;
    uint32_t *mix = pmc_smix + threadIdx.x * MHF_MIX_STRIDE;
    uint8_t h[32];
    for (uint32_t j = 0; j < per_thread; j++) {
        // interleaved: adjacent threads take adjacent nonces (the result does not matter, only the coverage)
        uint64_t nonce = start + tid + (uint64_t)j * total;
        mhf::hash_lane_g(hdr, nonce, dag, items, mix, h);
        if (pmc_meets(h, sh_target)) {
            uint32_t k = atomicAdd(count, 1u);
            if (k < PMC_MAX_HITS) hits[k] = nonce;
        }
    }
}

// The verification hash: the fast path needs a whole warp, so 32 threads compute the same nonce
// and thread 0 writes the result.
MH_KERNEL MH_SEARCH_BOUNDS void k_one(const uint8_t *header, uint64_t nonce, const uint32_t *dag, MhFastMod items,
                      uint8_t *out) {
    uint32_t *mix = pmc_smix + threadIdx.x * MHF_MIX_STRIDE;
    uint32_t hdr[20];
    for (int i = 0; i < 20; i++) hdr[i] = mh_get_u32le(header + i * 4);
    uint8_t h[32];
    mhf::hash_lane_g(hdr, nonce, dag, items, mix, h);
    if (threadIdx.x == 0)
        for (int i = 0; i < 32; i++) out[i] = h[i];
}

// The same two kernels with the compact DAG (mh1_fast.cuh, expand_item): `full8` of every 8 accesses
// read `dag`, the rest `cdag`. Separate kernels, so the HIP plugin and the per-epoch (NVRTC) kernels
// keep the signature they have.
MH_KERNEL MH_SEARCH_BOUNDS void k_search_c(const uint8_t *header, const uint8_t *target, uint64_t start,
                                           uint32_t per_thread, const uint32_t *dag, const uint32_t *cdag,
                                           uint32_t full8, MhFastMod items, uint64_t *hits, uint32_t *count) {
    __shared__ uint32_t sh_header[20];
    __shared__ uint8_t sh_target[32];
    if (threadIdx.x < 20) sh_header[threadIdx.x] = mh_get_u32le(header + threadIdx.x * 4);
    if (threadIdx.x < 32) sh_target[threadIdx.x] = target[threadIdx.x];
    __syncthreads();
    uint32_t hdr[20];
#pragma unroll
    for (int i = 0; i < 20; i++) hdr[i] = sh_header[i];
    uint64_t tid = (uint64_t)blockIdx.x * blockDim.x + threadIdx.x;
    uint64_t total = (uint64_t)gridDim.x * blockDim.x;
    uint32_t *mix = pmc_smix + threadIdx.x * MHF_MIX_STRIDE;
    uint8_t h[32];
    for (uint32_t j = 0; j < per_thread; j++) {
        uint64_t nonce = start + tid + (uint64_t)j * total;
        mhf::hash_lane_g(hdr, nonce, dag, items, mix, h, cdag, full8);
        if (pmc_meets(h, sh_target)) {
            uint32_t k = atomicAdd(count, 1u);
            if (k < PMC_MAX_HITS) hits[k] = nonce;
        }
    }
}

MH_KERNEL MH_SEARCH_BOUNDS void k_one_c(const uint8_t *header, uint64_t nonce, const uint32_t *dag,
                                        const uint32_t *cdag, uint32_t full8, MhFastMod items, uint8_t *out) {
    uint32_t *mix = pmc_smix + threadIdx.x * MHF_MIX_STRIDE;
    uint32_t hdr[20];
    for (int i = 0; i < 20; i++) hdr[i] = mh_get_u32le(header + i * 4);
    uint8_t h[32];
    mhf::hash_lane_g(hdr, nonce, dag, items, mix, h, cdag, full8);
    if (threadIdx.x == 0)
        for (int i = 0; i < 32; i++) out[i] = h[i];
}
