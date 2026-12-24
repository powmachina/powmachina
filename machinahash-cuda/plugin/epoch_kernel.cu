// One per-epoch kernel of the main plugin: plugin/build.sh compiles this with -DMH_EPOCH_INDEX=<n> to PTX.
#include "epoch_ops.h"
#include "../src/search_reg.cuh"
