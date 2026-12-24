// The per-epoch search kernels of the main CUDA plugin: the mix in registers (mh1_reg.cuh), the epoch's
// RANDMATH sequence as literals (MH_EPOCH_OPS). plugin/build.sh compiles this file to PTX once per epoch
// of plugin/epoch_ops.h and packs the results into the plugin; the driver compiles the PTX for the card
// when the epoch starts. The generic kernels of search.cuh mine outside that window.
//
// C names: the plugin looks the kernels up by name in the loaded PTX.
#pragma once
#include <stdint.h>

#include "compat.cuh"
#include "mh1.cuh"
#include "mh1_fast.cuh"
#include "mh1_reg.cuh"
#include "reg_layout.h"

// The staging areas of the block's warps (MHR_STAGE_WORDS(rows) words each); nothing when full8 is 0.
extern __shared__ uint32_t pmr_stage[];

#define PMR_MAX_HITS 64  // PMC_MAX_HITS of search.cuh

// The hash is less than or equal to the target (both big-endian) — as pmc_meets in search.cuh.
__device__ __forceinline__ bool pmr_meets(const uint8_t h[32], const uint8_t *target) {
#pragma unroll
    for (int i = 0; i < 32; i++) {
        if (h[i] < target[i]) return true;
        if (h[i] > target[i]) return false;
    }
    return true;
}

// The role of a warp and its staging area. `mem` of every 16 warps (counted over the whole grid) are
// memory warps: they read the full DAG at every access, so they wait for memory and hardly compute. The
// other warps take `full8` and, at 0, compute all the time. A warp that mixes both stands still while it
// waits for a full item, and on a card at its power limit the idle arithmetic is what costs: an RTX PRO
// 6000 at 450 W gave 2.62 MH/s with every warp at 4 of 8 and 2.75-2.78 with 3 or 4 memory warps of 16.
// Only a warp that reads in full has a staging area (pmr_slots, src/reg_layout.h).

// As k_search_c in search.cuh, with two differences. `rows` is the size of a staging area (32, 16 or 8
// items), `mem` the number of memory warps in every 16. And the nonces [start, start + threads x
// per_thread) are handed out from the counter `next` (zeroed by the host before the launch), 32 at a
// time: a memory warp and a computing warp take different times for a hash, and each takes new work as
// soon as it is done. The launch still covers exactly that range, every nonce once.
//
// With `one` set it is the verification hash instead (k_one_c): every thread of the single 32-thread
// block computes the nonce `start` — the kernel needs a whole warp — and thread 0 writes the hash there.
// One kernel for both, so that the check runs the very code that mines, and the plugin carries one
// kernel per epoch, not two.
extern "C" __global__ void k_search_r(const uint8_t *header, const uint8_t *target, uint64_t start,
                                      uint32_t per_thread, const uint32_t *dag, const uint32_t *cdag,
                                      uint32_t full8, uint32_t rows, MhFastMod items, uint64_t *hits,
                                      uint32_t *count, uint8_t *one, uint32_t mem, unsigned long long *next) {
    __shared__ uint32_t sh_header[20];
    __shared__ uint8_t sh_target[32];
    if (threadIdx.x < 20) sh_header[threadIdx.x] = mh_get_u32le(header + threadIdx.x * 4);
    if (threadIdx.x < 32) sh_target[threadIdx.x] = one ? (uint8_t)0 : target[threadIdx.x];
    __syncthreads();
    const uint32_t lane = threadIdx.x & 31u, w = threadIdx.x >> 5, wpb = blockDim.x >> 5;
    const uint32_t gw0 = blockIdx.x * wpb;
    const uint32_t f8 = pmr_mem_warp(gw0 + w, mem) ? 8u : full8;
    uint32_t slot = w;
    if (full8 == 0) {
        slot = 0;
        for (uint32_t x = 0; x < w; x++) slot += pmr_mem_warp(gw0 + x, mem) ? 1u : 0u;
    }
    uint32_t *stage = pmr_stage + slot * MHR_STAGE_WORDS(rows);
    const unsigned long long total = (unsigned long long)gridDim.x * blockDim.x * per_thread;
    uint8_t h[32];
    for (;;) {
        // the whole warp takes 32 nonces together and leaves together
        unsigned long long base = 0;
        if (!one) {
            if (lane == 0) base = atomicAdd(next, 32ull);
            base = __shfl_sync(0xffffffffu, base, 0);
            if (base >= total) break;
        }
        uint64_t nonce = one ? start : start + base + lane;
        // the header is read here, for every hash, not held across the loop: the mix needs the registers
        uint32_t hdr[20];
#pragma unroll
        for (int i = 0; i < 20; i++) hdr[i] = sh_header[i];
        mhf::hash_lane_g_r(hdr, nonce, dag, items, h, cdag, f8, rows, stage);
        if (one) {
            if (threadIdx.x == 0)
                for (int i = 0; i < 32; i++) one[i] = h[i];
            break;
        }
        if (pmr_meets(h, sh_target)) {
            uint32_t k = atomicAdd(count, 1u);
            if (k < PMR_MAX_HITS) hits[k] = nonce;
        }
    }
}
