// Lane G with the mix in registers — the per-epoch kernel of the main plugin (src/search_reg.cuh).
//
// The shared-memory kernel (mh1_fast.cuh) keeps 272 B of mix per thread in shared memory, and ~100 kB of
// shared memory per SM then allows 8-10 warps per SM. Here the mix lives in 64 registers and shared
// memory holds only a staging area for the full read, so 16 warps fit (128 registers).
// RTX PRO 6000 at 450 W: 2.6 MH/s against 2.4 (both with the epoch's RANDMATH compiled in).
//
// It needs MH_EPOCH_OPS: registers have no index, so everything that touches the mix must be a
// constant. The words RANDMATH touches depend on k mod 64 — each residue gets its own straight-line
// code behind a switch. The same holds for the XOF helpers: their output loops are unrolled here.
//
// The staging area is `rows` items per warp (32, 16 or 8, chosen by the tuning). Shared memory and the L1
// cache share one pool per SM, and this kernel is sensitive to the L1 it is left with: on an RTX PRO
// 6000, 16 kB of shared memory more per block cost 13 %. With 16 rows (4.4 kB per warp, two steps per
// full read) that card is at its best; an RTX 4080 with 16 warps per SM gave 0.96 MH/s with 16 rows and
// 1.04-1.31 with 8 (four steps per full read: more instructions, half the shared memory). A card that
// reads the compact DAG only (full8 = 0) needs no staging area at all. 32 rows (8.7 kB, the whole warp in
// one step) are too much for every warp of an SM, but not for the few memory warps of src/search_reg.cuh:
// with 3 or 4 of 16 an RTX PRO 6000 gave 2.75-2.78 MH/s with 32 rows and 2.73 with 16.
//
// Tried and dropped (all bit-exact, none faster on an RTX PRO 6000): two lanes asking for both sectors
// of a compact item at once, all 16 loads of a full item before the first store, different warps taking
// different accesses as full, the next index computed after the first of the four compressions,
// sixteenths instead of eighths, the mix in global memory (4x slower), cuda::memcpy_async into the
// staging area, every lane loading its own full item (fine at 1 of 8, a third of the speed at 2 of 8).
#pragma once
#include "mh1_fast.cuh"
#include "reg_layout.h"
#ifndef MH_EPOCH_OPS
#error "mh1_reg.cuh needs MH_EPOCH_OPS"
#endif

namespace mhf {

// The staging area of a warp for the full read: `rows` items at a time, rows padded like the mix rows of
// the shared-memory kernel.
#define MHR_STAGE_STRIDE PMR_STAGE_STRIDE  // src/reg_layout.h, shared with the host
#define MHR_STAGE_WORDS(rows) ((rows) * MHR_STAGE_STRIDE)

// xof_words with the output loop unrolled: the indices into the mix stay constants.
template <int LEN, typename Word, typename Out>
__device__ __forceinline__ void xof_words_u(Word word, int nout, Out out) {
    constexpr int NB = (LEN + 63) / 64;
    constexpr int LAST = LEN - (NB - 1) * 64;
    uint32_t cv[8];
#pragma unroll
    for (int i = 0; i < 8; i++) cv[i] = B3_IV[i];
#pragma unroll
    for (int b = 0; b < NB - 1; b++) {
        uint32_t blk[16], st[16];
#pragma unroll
        for (int i = 0; i < 16; i++) blk[i] = word(b * 16 + i);
        b3_compress(cv, blk, 64, 0, b == 0 ? B3_CHUNK_START : 0u, st);
#pragma unroll
        for (int i = 0; i < 8; i++) cv[i] = st[i];
    }
    uint32_t last[16];
#pragma unroll
    for (int i = 0; i < 16; i++) last[i] = ((NB - 1) * 16 + i) * 4 < LEN ? word((NB - 1) * 16 + i) : 0u;
    const uint32_t flags = (NB == 1 ? B3_CHUNK_START : 0u) | B3_CHUNK_END | B3_ROOT;
#pragma unroll
    for (int t = 0; t < nout; t++) {
        uint32_t st[16];
        b3_compress(cv, last, LAST, (uint64_t)t, flags, st);
        out(t, st);
    }
}

// round_words over a mix in registers: the new mix is built aside, the old one is still being read.
__device__ __forceinline__ void round_words_r(uint32_t *mix) {
    auto m = [&](int k) -> uint32_t { return k < MIX_WORDS ? mix[k] : 0u; };
    auto word = [&](int w) -> uint32_t {
        if (w < 7) return BROUND_W[w];
        if (w == 7) return BROUND_W[7] | (m(0) << 8);
        return (m(w - 8) >> 24) | (m(w - 7) << 8);
    };
    uint32_t nm[MIX_WORDS];
    xof_words_u<29 + 256>(word, 4, [&](int t, const uint32_t *st) {
#pragma unroll
        for (int i = 0; i < 16; i++) nm[t * 16 + i] = st[i];
    });
#pragma unroll
    for (int i = 0; i < MIX_WORDS; i++) mix[i] = nm[i];
}

// RANDMATH of the access k = n (mod 64), and the word the next index is read from.
#define MHR_CASE(n)                            \
    case (n): {                                \
        mh_randmath(mix, (uint32_t)(n));       \
        iw = mix[(((n) + 1) * 7) % MIX_WORDS]; \
    } break;
#define MHR_CASE8(b) \
    MHR_CASE(b) MHR_CASE(b + 1) MHR_CASE(b + 2) MHR_CASE(b + 3) MHR_CASE(b + 4) MHR_CASE(b + 5) MHR_CASE(b + 6) MHR_CASE(b + 7)

// The full read of one access: the warp reads together, as in the shared-memory kernel — 16 lanes load
// one item 16 B at a time (whole lines from DRAM; a lane loading its own item alone reached a third of
// the bandwidth). ROWS owners at a time go through the staging area, then each owner folds its own item
// into its registers.
template <int ROWS>
__device__ __forceinline__ void full_read_r(uint32_t *mix, const uint32_t *dag, uint32_t idx, uint32_t *stage) {
    const uint32_t lane = threadIdx.x & 31u;
    const uint32_t half = lane >> 4, part = lane & 15u;
    // at most 8 loads are held at a time (32 registers beside the 64 of the mix): the 32 rows of a memory
    // warp come in two batches, with all 16 loads held at once the kernel spills on every architecture
    constexpr int BATCH = ROWS / 2 < 8 ? ROWS / 2 : 8;
#pragma unroll
    for (int ph = 0; ph < 32 / ROWS; ph++) {
#pragma unroll
        for (int bt = 0; bt < ROWS / 2; bt += BATCH) {
            uint4 v[BATCH];
#pragma unroll
            for (int it = 0; it < BATCH; it++) {
                uint32_t owner = (uint32_t)(ph * ROWS + (bt + it) * 2) + half;
                uint32_t oidx = __shfl_sync(0xffffffffu, idx, owner);
                v[it] = __ldg((const uint4 *)(dag + (size_t)oidx * DAG_ITEM_WORDS) + part);
            }
#pragma unroll
            for (int it = 0; it < BATCH; it++)
                ((uint4 *)(stage + ((uint32_t)(bt + it) * 2u + half) * MHR_STAGE_STRIDE))[part] = v[it];
        }
        __syncwarp();
        if (lane / ROWS == (uint32_t)ph) {
            const uint4 *row = (const uint4 *)(stage + (lane % ROWS) * MHR_STAGE_STRIDE);
#pragma unroll
            for (int q = 0; q < 16; q++) {
                uint4 w = row[q];
                mix[q * 4 + 0] = mh_fnv1a(mix[q * 4 + 0], w.x);
                mix[q * 4 + 1] = mh_fnv1a(mix[q * 4 + 1], w.y);
                mix[q * 4 + 2] = mh_fnv1a(mix[q * 4 + 2], w.z);
                mix[q * 4 + 3] = mh_fnv1a(mix[q * 4 + 3], w.w);
            }
        }
        __syncwarp();
    }
}

// `stage` is the staging area of this thread's warp (MHR_STAGE_WORDS(rows) words of shared memory; rows
// is 32, 16 or 8, and unused when full8 is 0). The whole warp must be in the loop together, as in the
// shared-memory kernel. `full8` as there.
__device__ __forceinline__ void b_core_r(const uint32_t seed[8], const uint32_t *dag, MhFastMod items,
                                         uint32_t state[8], const uint32_t *cdag, uint32_t full8,
                                         uint32_t rows, uint32_t *stage) {
    uint32_t mix[MIX_WORDS];
    auto iwf = [&](int w) -> uint32_t { return w < 6 ? BCORE_W[w] : (w < 14 ? seed[w - 6] : 0u); };
    xof_words_u<24 + 32>(iwf, 4, [&](int t, const uint32_t *st) {
#pragma unroll
        for (int i = 0; i < 16; i++) mix[t * 16 + i] = st[i];
    });

    for (uint32_t r = 0; r < G_B_ROUNDS; r++) {
        uint32_t iw = mix[0];
        for (uint32_t k = 0; k < G_B_ACCESSES; k++) {
            uint32_t idx = mh_fastmod(mh_fnv1a(iw ^ k, r), items);
            if ((k & 7u) >= full8) {
                // the compact item: 64 B read, four compressions (the compiler shares what the four have
                // in common — the part of the first round the counter does not reach)
                const uint4 *src = (const uint4 *)(cdag + (size_t)idx * MH_COMPACT_WORDS);
                uint32_t c[MH_COMPACT_WORDS];
#pragma unroll
                for (int q = 0; q < 4; q++) {
                    uint4 v = __ldg(src + q);
                    c[q * 4 + 0] = v.x;
                    c[q * 4 + 1] = v.y;
                    c[q * 4 + 2] = v.z;
                    c[q * 4 + 3] = v.w;
                }
#pragma unroll
                for (uint32_t t = 0; t < 4; t++) {
                    uint32_t st[16];
                    expand_item(c, t, st);
#pragma unroll
                    for (int i = 0; i < 16; i++) mix[t * 16 + i] = mh_fnv1a(mix[t * 16 + i], st[i]);
                }
            } else if (rows == 16u) {
                full_read_r<16>(mix, dag, idx, stage);
            } else if (rows == 32u) {
                full_read_r<32>(mix, dag, idx, stage);
            } else {
                full_read_r<8>(mix, dag, idx, stage);
            }
            switch (k & 63u) {
                MHR_CASE8(0) MHR_CASE8(8) MHR_CASE8(16) MHR_CASE8(24)
                MHR_CASE8(32) MHR_CASE8(40) MHR_CASE8(48) MHR_CASE8(56)
            }
        }
        round_words_r(mix);
    }

    // state <- XOF32(BCORE ‖ "out" ‖ mix ‖ rounds LE ‖ accesses LE), the mix at offset 27
    auto e = [&](int k) -> uint32_t {
        if (k < MIX_WORDS) return mix[k];
        if (k == MIX_WORDS) return G_B_ROUNDS;
        if (k == MIX_WORDS + 1) return G_B_ACCESSES;
        return 0u;
    };
    auto ow = [&](int w) -> uint32_t {
        if (w < 6) return BOUT_W[w];
        if (w == 6) return BOUT_W[6] | (e(0) << 24);
        return (e(w - 7) >> 8) | (e(w - 6) << 24);
    };
    xof_words<27 + 256 + 8>(ow, 1, [&](int, const uint32_t *st) {
#pragma unroll
        for (int i = 0; i < 8; i++) state[i] = st[i];
    });
}

// One lane G hash, as hash_lane_g.
__device__ __forceinline__ void hash_lane_g_r(const uint32_t hdr[20], uint64_t nonce, const uint32_t *dag,
                                              MhFastMod items, uint8_t out[32], const uint32_t *cdag,
                                              uint32_t full8, uint32_t rows, uint32_t *stage) {
    uint32_t seed[8], state[8];
    seed_words(hdr, nonce, seed);
    b_core_r(seed, dag, items, state, cdag, full8, rows, stage);
    auto fw = [&](int w) -> uint32_t {
        if (w < 6) return FINAL_W[w];
        if (w < 14) return state[w - 6];
        if (w < 22) return seed[w - 14];
        if (w == 22) return (uint32_t)MH_LANE_G;
        return 0u;
    };
    xof_words<24 + 32 + 32 + 1>(fw, 1, [&](int, const uint32_t *st) {
#pragma unroll
        for (int i = 0; i < 8; i++) {
            out[i * 4 + 0] = (uint8_t)st[i];
            out[i * 4 + 1] = (uint8_t)(st[i] >> 8);
            out[i * 4 + 2] = (uint8_t)(st[i] >> 16);
            out[i * 4 + 3] = (uint8_t)(st[i] >> 24);
        }
    });
}

}  // namespace mhf
