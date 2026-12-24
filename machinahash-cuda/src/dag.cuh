// Generating DAG items from the cache — a port of `Cache.datasetItem` from internal/mh/dag.go.
//
// The cache is built on the CPU (it is serial, every item depends on the previous one) and uploaded to
// VRAM. The GPU computes the dataset itself: 256 independent reads from the cache per item
// parallelize well as long as the cache fits in L2.
#pragma once
#include <stdint.h>

#include "blake3.cuh"
#include "mh1_fast.cuh"
#include "params.cuh"

// `xof(DOMAIN_ITEM, &[&idx.to_le_bytes(), &parent0], &mut seed)` — the domain, 8 B of index, 64 B of
// the parent. 95 B in total, so one BLAKE3 chunk. Then the 256 parents. `out` is the item before its
// final hash (`pre`).
__device__ __forceinline__ void mh_dag_prefinal(uint32_t idx, const uint32_t *cache,
                                                uint32_t cache_items, uint32_t out[DAG_ITEM_WORDS]) {
    uint8_t buf[MH_DOMAIN_ITEM_LEN + 8 + CACHE_ITEM_BYTES];
#pragma unroll
    for (int i = 0; i < MH_DOMAIN_ITEM_LEN; i++) buf[i] = MH_DOMAIN_ITEM[i];

    uint64_t idx64 = idx;
#pragma unroll
    for (int i = 0; i < 8; i++) buf[MH_DOMAIN_ITEM_LEN + i] = (uint8_t)(idx64 >> (i * 8));

    const uint32_t *p0 = cache + (size_t)(idx % cache_items) * CACHE_ITEM_WORDS;
#pragma unroll
    for (int k = 0; k < CACHE_ITEM_WORDS; k++) {
#pragma unroll
        for (int b = 0; b < 4; b++) {
            buf[MH_DOMAIN_ITEM_LEN + 8 + k * 4 + b] = (uint8_t)(p0[k] >> (b * 8));
        }
    }

    uint8_t seed[DAG_ITEM_BYTES];
    b3_xof(buf, MH_DOMAIN_ITEM_LEN + 8 + CACHE_ITEM_BYTES, seed, DAG_ITEM_BYTES);
#pragma unroll
    for (int i = 0; i < DAG_ITEM_WORDS; i++) {
        out[i] = (uint32_t)seed[i * 4] | ((uint32_t)seed[i * 4 + 1] << 8) |
                 ((uint32_t)seed[i * 4 + 2] << 16) | ((uint32_t)seed[i * 4 + 3] << 24);
    }

    for (uint32_t j = 0; j < DAG_PARENTS; j++) {
        uint32_t p = mh_fnv1a(idx ^ j, out[j % DAG_ITEM_WORDS]) % cache_items;
        const uint32_t *parent = cache + (size_t)p * CACHE_ITEM_WORDS;
        uint32_t base = (j % 4) * CACHE_ITEM_WORDS;
#pragma unroll
        for (int k = 0; k < CACHE_ITEM_WORDS; k++) {
            out[base + k] = mh_fnv1a(out[base + k], parent[k]);
        }
    }
}

__device__ __forceinline__ void mh_dag_item(uint32_t idx, const uint32_t *cache,
                                            uint32_t cache_items, uint32_t out[DAG_ITEM_WORDS]) {
    mh_dag_prefinal(idx, cache, cache_items, out);

    // the final xof: the domain + "fin" + 256 B of mix = 282 B, again one chunk
    uint8_t fbuf[MH_DOMAIN_ITEM_LEN + 3 + DAG_ITEM_BYTES];
#pragma unroll
    for (int i = 0; i < MH_DOMAIN_ITEM_LEN; i++) fbuf[i] = MH_DOMAIN_ITEM[i];
    fbuf[MH_DOMAIN_ITEM_LEN + 0] = 'f';
    fbuf[MH_DOMAIN_ITEM_LEN + 1] = 'i';
    fbuf[MH_DOMAIN_ITEM_LEN + 2] = 'n';
#pragma unroll
    for (int i = 0; i < DAG_ITEM_WORDS; i++) {
#pragma unroll
        for (int b = 0; b < 4; b++) {
            fbuf[MH_DOMAIN_ITEM_LEN + 3 + i * 4 + b] = (uint8_t)(out[i] >> (b * 8));
        }
    }
    uint8_t fin[DAG_ITEM_BYTES];
    b3_xof(fbuf, MH_DOMAIN_ITEM_LEN + 3 + DAG_ITEM_BYTES, fin, DAG_ITEM_BYTES);
#pragma unroll
    for (int i = 0; i < DAG_ITEM_WORDS; i++) {
        out[i] = (uint32_t)fin[i * 4] | ((uint32_t)fin[i * 4 + 1] << 8) |
                 ((uint32_t)fin[i * 4 + 2] << 16) | ((uint32_t)fin[i * 4 + 3] << 24);
    }
}

// One thread = one dataset item.
MH_KERNEL void k_dag_build(const uint32_t *cache, uint32_t cache_items, uint32_t *dataset,
                            uint32_t dataset_items) {
    uint32_t i = blockIdx.x * blockDim.x + threadIdx.x;
    if (i >= dataset_items) return;
    uint32_t item[DAG_ITEM_WORDS];
    mh_dag_item(i, cache, cache_items, item);
    uint32_t *dst = dataset + (size_t)i * DAG_ITEM_WORDS;
#pragma unroll
    for (int k = 0; k < DAG_ITEM_WORDS; k++) dst[k] = item[k];
}

// The compact form of an item (mh1_fast.cuh, expand_item) from `pre`: the chaining value after the
// four full blocks of ITEM ‖ "fin" ‖ pre, and its 26 B last block. pre sits at byte 26 of the input,
// so input word w is pre[w-7] >> 16 | pre[w-6] << 16.
__device__ __forceinline__ void mh_item_compact(const uint32_t pre[DAG_ITEM_WORDS], uint32_t c[MH_COMPACT_WORDS]) {
    auto word = [&](int w) -> uint32_t {
        if (w < 6) return mhf::ITEM_FIN_W[w];
        if (w == 6) return mhf::ITEM_FIN_W[6] | (pre[0] << 16);
        return (pre[w - 7] >> 16) | (w - 6 < DAG_ITEM_WORDS ? pre[w - 6] << 16 : 0u);
    };
    uint32_t cv[8];
#pragma unroll
    for (int i = 0; i < 8; i++) cv[i] = B3_IV[i];
#pragma unroll
    for (int b = 0; b < 4; b++) {
        uint32_t blk[16], st[16];
#pragma unroll
        for (int i = 0; i < 16; i++) blk[i] = word(b * 16 + i);
        b3_compress(cv, blk, 64, 0, b == 0 ? B3_CHUNK_START : 0u, st);
#pragma unroll
        for (int i = 0; i < 8; i++) cv[i] = st[i];
    }
#pragma unroll
    for (int i = 0; i < 8; i++) c[i] = cv[i];
#pragma unroll
    for (int i = 0; i < 7; i++) c[8 + i] = word(64 + i);
    c[15] = 0u;
}

// One thread = one item, written in full (through the compact form's expansion, so the full dataset
// checks the expansion too) and/or compact. Either output may be null.
MH_KERNEL void k_dag_build2(const uint32_t *cache, uint32_t cache_items, uint32_t *dataset,
                            uint32_t *compact, uint32_t dataset_items) {
    uint32_t i = blockIdx.x * blockDim.x + threadIdx.x;
    if (i >= dataset_items) return;
    uint32_t pre[DAG_ITEM_WORDS], c[MH_COMPACT_WORDS];
    mh_dag_prefinal(i, cache, cache_items, pre);
    mh_item_compact(pre, c);
    if (compact) {
        uint32_t *dst = compact + (size_t)i * MH_COMPACT_WORDS;
#pragma unroll
        for (int k = 0; k < MH_COMPACT_WORDS; k++) dst[k] = c[k];
    }
    if (dataset) {
        uint32_t *dst = dataset + (size_t)i * DAG_ITEM_WORDS;
        for (uint32_t t = 0; t < 4; t++) {
            uint32_t st[16];
            mhf::expand_item(c, t, st);
#pragma unroll
            for (int k = 0; k < 16; k++) dst[t * 16 + k] = st[k];
        }
    }
}
