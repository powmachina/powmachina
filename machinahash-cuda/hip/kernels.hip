// The HIP device code: nothing but the shared sources from ../src, compiled by hipcc into a code object
// (--genco) that the host (powm_hip.cpp) loads with hipModuleLoadData. No kernel is written here —
// rule 1, one implementation for NVIDIA and AMD alike.
#include <stddef.h>

#include "../src/compat.cuh"
#include "../src/dag.cuh"
#include "../src/mh1.cuh"
#include "../src/mh1_fast.cuh"
#include "../src/search.cuh"
#include "layout.h"

static_assert(PMH_DAG_ITEM_BYTES == DAG_ITEM_BYTES, "DAG_ITEM_BYTES");
static_assert(PMH_CACHE_ITEM_WORDS == CACHE_ITEM_WORDS, "CACHE_ITEM_WORDS");
static_assert(PMH_MIX_STRIDE == MHF_MIX_STRIDE, "MHF_MIX_STRIDE");
static_assert(PMH_RANDMATH_OPS == RANDMATH_OPS, "RANDMATH_OPS");
static_assert(PMH_MAX_HITS == PMC_MAX_HITS, "PMC_MAX_HITS");
static_assert(sizeof(PmhFastMod) == sizeof(MhFastMod) && offsetof(PmhFastMod, m) == offsetof(MhFastMod, m) &&
                  offsetof(PmhFastMod, d) == offsetof(MhFastMod, d),
              "MhFastMod layout");
static_assert(sizeof(PmhMathOp) == sizeof(MhMathOp), "MhMathOp layout");
