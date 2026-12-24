// The shared-memory layout of the per-epoch kernel k_search_r (src/search_reg.cuh), for the kernel and
// for the host that sizes a block's shared memory (plugin/powm_cuda.cu): one definition for both.
#pragma once
#include <stdint.h>

#ifdef __CUDACC__
#define PMR_BOTH __host__ __device__
#else
#define PMR_BOTH
#endif

// A row of a staging area in words: a DAG item (64 words) and a pad that keeps the rows of a warp off
// the same shared-memory banks.
#define PMR_STAGE_STRIDE (64 + 4)

// `mem` of every 16 warps, counted over the whole grid, are memory warps (search_reg.cuh).
PMR_BOTH inline bool pmr_mem_warp(uint32_t warp, uint32_t mem) { return (warp & 15u) < mem; }

// The staging areas a block of `wpb` warps needs: one for every warp that reads the full DAG — all of
// them when full8 is not 0, else the memory warps of the block with the most (the first one).
PMR_BOTH inline uint32_t pmr_slots(uint32_t wpb, uint32_t full8, uint32_t mem) {
    if (full8 != 0) return wpb;
    if (mem > 16u) mem = 16u;
    if (wpb < 16u) return wpb < mem ? wpb : mem;
    return (wpb / 16u) * mem + (wpb % 16u < mem ? wpb % 16u : mem);
}
