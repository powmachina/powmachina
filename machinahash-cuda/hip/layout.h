// The host side of the HIP plugin is plain C++ (g++ / MinGW), it never sees the device headers. The few
// sizes it needs are repeated here, and kernels.hip checks them against src/ with static_assert, so a
// change in src/ that the host would not know about breaks the build instead of the hash.
#pragma once
#include <stdint.h>

#define PMH_DAG_ITEM_BYTES 256
#define PMH_CACHE_ITEM_WORDS 16
#define PMH_MIX_STRIDE 68
#define PMH_RANDMATH_OPS 16
#define PMH_MAX_HITS 64

struct PmhFastMod {  // = MhFastMod (src/mh1.cuh), passed by value to k_search / k_one
    uint64_t m;
    uint32_t d;
};
struct PmhMathOp {  // = MhMathOp
    uint8_t kind, src, dst;
};

static inline PmhFastMod pmh_fastmod_init(uint32_t d) {  // = mh_fastmod_init
    PmhFastMod f;
    f.d = d;
    f.m = (uint64_t)(~0ull) / d + 1;
    return f;
}
