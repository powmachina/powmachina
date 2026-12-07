// CUDA/HIP compatibility — the only place where the two toolchains differ.
//
// The kernels are written once (rule 1: one implementation). The same files are compiled by nvcc for
// NVIDIA and by hipcc for AMD; this header maps the few intrinsics whose spelling differs.
//
// AMD: only wave32 targets (RDNA, gfx10xx/gfx11xx/gfx12xx). The fast path (mh1_fast.cuh) splits work
// across a 32-thread warp; on a wave64 GPU (GCN/CDNA) it would silently compute something else, so the
// build refuses it.
#pragma once

#if defined(__HIPCC__) || defined(__HIP_PLATFORM_AMD__)
#include <hip/hip_runtime.h>
#if defined(__HIP_DEVICE_COMPILE__) && defined(__AMDGCN_WAVEFRONT_SIZE) && __AMDGCN_WAVEFRONT_SIZE != 32
#error "MachinaHash-G kernels need a 32-wide wavefront (RDNA, -mno-wavefrontsize64)"
#endif
// The width argument keeps the exchange inside the 32-thread group even if the hardware wave were wider.
#define MH_SHFL(v, src) __shfl((v), (int)(src), 32)
// Kernels get C names so the HIP host can find them in the code object (hipModuleGetFunction).
#define MH_KERNEL extern "C" __global__
// The search kernels never run with more than 256 threads per block (the plugins' tuning tops out
// there). HIP otherwise assumes 1024, caps the registers for that and spills the B-core state to
// scratch memory; CUDA's compiler does not need the hint, so it is left out there.
#define MH_SEARCH_BOUNDS __launch_bounds__(256)
#else
#define MH_SHFL(v, src) __shfl_sync(0xffffffffu, (v), (src))
#define MH_KERNEL __global__
#define MH_SEARCH_BOUNDS
#endif
