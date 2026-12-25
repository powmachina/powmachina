// libpowm-cuda — the implementation. The kernel is the same mh1.cuh that passed 500/500 vectors
// bit-exact (tests/test_lanes.cu); this is only the wrapper: the DAG on the card, the search and the
// grid tuning.
//
// Built with -DPOWM_NVRTC (the Pascal/Volta plugin only), the plugin compiles the search kernel once
// more at every epoch (NVRTC, linked in statically) with that epoch's RANDMATH sequence as
// literals: the per-step switch and the index arithmetic fold away (+11 % on a Titan V
// power-limited to 135 W, k_search 168 → 128 registers; +2 % on an RTX 3090 and nothing on an RTX
// PRO 6000, which are bound by memory, not by instructions). It is the same source — kernel_src.h
// is a generated copy of src/ — and pmc_hash runs the same compiled code, so the miner's check
// against internal/mh at every epoch covers it. When NVRTC fails (or POWM_GPU_SPECIALIZE=0) the
// generic kernel, compiled by nvcc with the sequence in constant memory, mines instead. The main
// plugin (CUDA 13, Turing and newer) is built without it: NVRTC makes the plugin ~30× larger.
//
// Built with -DPOWM_EPOCH_PACK (the main plugin), it carries a per-epoch kernel of another kind for the
// epochs of plugin/epoch_ops.h: src/search_reg.cuh — the mix in registers, 16 warps per SM instead of
// 8-10 — compiled to PTX by plugin/build.sh and packed (src/unpack.h). The driver compiles the PTX for
// the card when the epoch starts. The tuning then also picks the size of that kernel's staging area,
// and whether a few warps of every SM should do nothing but read the full DAG while the others compute
// (memory warps, src/search_reg.cuh).
// Outside the window, or when the driver refuses the PTX, the generic kernel mines. pmc_hash runs the
// kernel that mines here too.
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <mutex>
#include <string>
#include <vector>

#ifdef POWM_NVRTC
#include <nvrtc.h>
#endif

#include "../src/dag.cuh"
#include "../src/mh1.cuh"
#include "../src/mh1_fast.cuh"
#include "../src/search.cuh"
#include "../src/tune.h"
#ifdef POWM_NVRTC
#include "kernel_src.h"
#endif
#ifdef POWM_EPOCH_PACK
#include "../src/unpack.h"
#include "epoch_ops.h"
#include "epoch_pack.h"
#endif
#include "../src/reg_layout.h"
#include "powm_cuda.h"

struct Ctx {
    int dev;
    cudaStream_t stream;
    uint32_t *dag;  // the full DAG, null when it did not fit (then compact reads only)
    size_t dag_bytes;
    uint32_t *cdag;  // the compact DAG, 64 B per item (src/mh1_fast.cuh, expand_item)
    size_t cdag_bytes;
    uint32_t full8;  // full8 of every 8 DAG reads go to `dag`, the rest to `cdag` (tuned per epoch)
    MhFastMod items;
    uint8_t *header, *target, *out32;
    uint64_t *hits;
    uint32_t *count;
    int tpb, blocks;
    uint32_t per_thread;
    bool epoch_ready, job_ready;
    // special = the per-epoch kernels are loaded and used instead of the generic ones (POWM_NVRTC).
    bool special;
    // reg = the packed per-epoch kernel (src/search_reg.cuh) is loaded and used (POWM_EPOCH_PACK);
    // rows = the size of a staging area, 32, 16 or 8 items; mem = how many of every 16 warps read the
    // full DAG only (memory warps, src/search_reg.cuh), the others then take full8; next = the nonce
    // counter of a launch; smem_max = the most dynamic shared memory a block of that kernel may ask for.
    bool reg;
    uint32_t rows, mem;
    unsigned long long *next;
    size_t smem_max;
#ifdef POWM_EPOCH_PACK
    cudaLibrary_t rlib;
    cudaKernel_t k_search_r;
    int rlib_epoch;  // the index into PMC_EPOCH_OPS of the loaded kernel, -1 = none
#endif
#ifdef POWM_NVRTC
    cudaLibrary_t lib;
    cudaKernel_t k_search_e, k_one_e;
    uint8_t lib_ops[RANDMATH_OPS * 3];
#endif
};

static int fail(char *err, int cap, const char *what, cudaError_t e) {
    if (err && cap > 0) snprintf(err, cap, "%s: %s", what, cudaGetErrorString(e));
    return (int)e == 0 ? 1 : (int)e;
}
#define TRY(x, what)                                    \
    do {                                                \
        cudaError_t e_ = (x);                           \
        if (e_ != cudaSuccess) return fail(err, err_cap, what, e_); \
    } while (0)

#ifdef POWM_NVRTC
static bool env_on(const char *name, bool dflt) {
    const char *v = getenv(name);
    if (!v || !*v) return dflt;
    return strcmp(v, "0") != 0;
}

// ---------------------------------------------------------------- the per-epoch kernel

// One compiled epoch per architecture, shared by the cards of a rig: eight cards compile once.
struct EpochBuild {
    int arch;
    uint8_t ops[RANDMATH_OPS * 3];
    std::vector<char> cubin;
    std::string search_name, one_name;
};
static std::mutex g_builds_mu;
static std::vector<EpochBuild> g_builds;

// Compiles search.cuh with MH_EPOCH_OPS for sm_<arch>. Returns "" or why it failed.
static std::string compile_epoch(int arch, const uint8_t *ops, EpochBuild &out) {
    std::string src = "#define MH_EPOCH_OPS";
    for (int i = 0; i < RANDMATH_OPS; i++)
        src += " MH_STEP(" + std::to_string(i) + "u, " + std::to_string(ops[i * 3]) + "u, " +
               std::to_string(ops[i * 3 + 1]) + "u, " + std::to_string(ops[i * 3 + 2]) + "u)";
    src += "\n#include \"search.cuh\"\n";
    nvrtcProgram prog = nullptr;
    nvrtcResult rc = nvrtcCreateProgram(&prog, src.c_str(), "powm_epoch.cu", pmc_src_count, pmc_src_texts,
                                        pmc_src_names);
    if (rc != NVRTC_SUCCESS) return std::string("nvrtcCreateProgram: ") + nvrtcGetErrorString(rc);
    nvrtcAddNameExpression(prog, "k_search");
    nvrtcAddNameExpression(prog, "k_one");
    std::string arch_opt = "--gpu-architecture=sm_" + std::to_string(arch);
    const char *opts[] = {arch_opt.c_str(), "--std=c++17"};
    rc = nvrtcCompileProgram(prog, 2, opts);
    std::string why;
    if (rc != NVRTC_SUCCESS) {
        why = std::string("nvrtc ") + arch_opt + ": " + nvrtcGetErrorString(rc);
        size_t n = 0;
        if (nvrtcGetProgramLogSize(prog, &n) == NVRTC_SUCCESS && n > 1) {
            std::string log(n, '\0');
            nvrtcGetProgramLog(prog, &log[0]);
            log.resize(strnlen(log.c_str(), n));
            size_t eol = log.find('\n');
            why += " — " + log.substr(0, eol == std::string::npos ? 200 : eol);
        }
    } else {
        const char *ks = nullptr, *k1 = nullptr;
        size_t n = 0;
        if (nvrtcGetLoweredName(prog, "k_search", &ks) != NVRTC_SUCCESS ||
            nvrtcGetLoweredName(prog, "k_one", &k1) != NVRTC_SUCCESS || nvrtcGetCUBINSize(prog, &n) != NVRTC_SUCCESS ||
            n == 0) {
            why = "nvrtc: no cubin";
        } else {
            out.search_name = ks;
            out.one_name = k1;
            out.cubin.resize(n);
            if (nvrtcGetCUBIN(prog, out.cubin.data()) != NVRTC_SUCCESS) why = "nvrtcGetCUBIN";
        }
    }
    nvrtcDestroyProgram(&prog);
    return why;
}

static void unload_epoch(Ctx *c) {
    if (c->lib) cudaLibraryUnload(c->lib);
    c->lib = nullptr;
    c->special = false;
}

// Loads the per-epoch kernels onto the card (compiling them first unless another card of the same
// architecture already did). Returns "" or why not; the caller then mines with the generic kernel.
static std::string load_epoch(Ctx *c, const uint8_t *ops, bool log) {
    if (c->lib && memcmp(c->lib_ops, ops, sizeof c->lib_ops) == 0) {
        c->special = true;
        return "";
    }
    unload_epoch(c);
    cudaDeviceProp p;
    if (cudaGetDeviceProperties(&p, c->dev) != cudaSuccess) return "cudaGetDeviceProperties";
    const int arch = p.major * 10 + p.minor;
    std::lock_guard<std::mutex> lock(g_builds_mu);
    EpochBuild *b = nullptr;
    for (auto &x : g_builds)
        if (x.arch == arch) b = &x;
    if (!b || memcmp(b->ops, ops, sizeof b->ops) != 0) {
        EpochBuild nb;
        nb.arch = arch;
        memcpy(nb.ops, ops, sizeof nb.ops);
        auto t0 = std::chrono::steady_clock::now();
        std::string why = compile_epoch(arch, ops, nb);
        if (!why.empty()) return why;
        if (log)
            fprintf(stderr, "powm-cuda: GPU %d: RANDMATH compiled for this epoch, sm_%d, %.1f s\n", c->dev, arch,
                    std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count());
        if (!b) {
            g_builds.push_back(std::move(nb));
            b = &g_builds.back();
        } else {
            *b = std::move(nb);
        }
    }
    cudaLibrary_t lib = nullptr;
    cudaError_t e = cudaLibraryLoadData(&lib, b->cubin.data(), nullptr, nullptr, 0, nullptr, nullptr, 0);
    if (e != cudaSuccess) return std::string("cudaLibraryLoadData: ") + cudaGetErrorString(e);
    cudaKernel_t ks = nullptr, k1 = nullptr;
    e = cudaLibraryGetKernel(&ks, lib, b->search_name.c_str());
    if (e == cudaSuccess) e = cudaLibraryGetKernel(&k1, lib, b->one_name.c_str());
    if (e != cudaSuccess) {
        cudaLibraryUnload(lib);
        return std::string("cudaLibraryGetKernel: ") + cudaGetErrorString(e);
    }
    c->lib = lib;
    c->k_search_e = ks;
    c->k_one_e = k1;
    memcpy(c->lib_ops, ops, sizeof c->lib_ops);
    c->special = true;
    if (log) {
        cudaFuncAttributes fa;
        if (cudaFuncGetAttributes(&fa, (const void *)ks) == cudaSuccess)
            fprintf(stderr, "powm-cuda: GPU %d: k_search %d registers (per-epoch)\n", c->dev, fa.numRegs);
    }
    return "";
}
#else
static void unload_epoch(Ctx *) {}
#endif

#ifdef POWM_EPOCH_PACK
static void unload_reg(Ctx *c) {
    if (c->rlib) cudaLibraryUnload(c->rlib);
    c->rlib = nullptr;
    c->rlib_epoch = -1;
    c->reg = false;
}

// Loads the packed kernel of the epoch with this RANDMATH sequence onto the card. Returns "" or why not;
// the caller then mines with the generic kernel.
static std::string load_reg(Ctx *c, const uint8_t *ops, bool log) {
    int e = -1;
    for (int i = 0; i < PMC_EPOCH_COUNT && i < PMC_PACK_COUNT; i++)
        if (memcmp(PMC_EPOCH_OPS[i], ops, RANDMATH_OPS * 3) == 0) e = i;
    if (e < 0) {
        unload_reg(c);
        return "this build carries the kernels of epochs " + std::to_string(PMC_EPOCH_FIRST) + "-" +
               std::to_string(PMC_EPOCH_FIRST + PMC_EPOCH_COUNT - 1) + " only — update the miner";
    }
    if (c->rlib && c->rlib_epoch == e) {
        c->reg = true;
        return "";
    }
    unload_reg(c);
    std::vector<unsigned char> ptx(PMC_PACK_RAW[e]);
    if (!pmz_unpack(PMC_PACK + PMC_PACK_OFF[e], PMC_PACK_OFF[e + 1] - PMC_PACK_OFF[e], ptx.data(), ptx.size()) ||
        ptx.back() != 0)
        return "the packed kernel does not unpack";
    auto t0 = std::chrono::steady_clock::now();
    // 128 registers per thread: 16 warps per SM (the kernel was measured that way; 112 cost 2 %).
    cudaJitOption jopt[] = {cudaJitMaxRegisters};
    void *jval[] = {(void *)(size_t)128};
    cudaLibrary_t lib = nullptr;
    cudaError_t err = cudaLibraryLoadData(&lib, ptx.data(), jopt, jval, 1, nullptr, nullptr, 0);
    if (err != cudaSuccess) {
        cudaGetLastError();
        return std::string("cudaLibraryLoadData: ") + cudaGetErrorString(err);
    }
    cudaKernel_t k = nullptr;
    err = cudaLibraryGetKernel(&k, lib, "k_search_r");
    if (err != cudaSuccess) {
        cudaGetLastError();
        cudaLibraryUnload(lib);
        return std::string("cudaLibraryGetKernel: ") + cudaGetErrorString(err);
    }
    // The staging areas of a 512-thread block go past the 48 kB a kernel gets unasked.
    cudaDeviceProp prop;
    c->smem_max = 48 * 1024;
    if (cudaGetDeviceProperties(&prop, c->dev) == cudaSuccess && prop.sharedMemPerBlockOptin > c->smem_max) {
        // the kernel's own 112 B (header and target) come out of the same budget
        size_t want = prop.sharedMemPerBlockOptin - 256;
        if (cudaFuncSetAttribute((const void *)k, cudaFuncAttributeMaxDynamicSharedMemorySize, (int)want) ==
            cudaSuccess)
            c->smem_max = want;
        else
            cudaGetLastError();
    }
    c->rlib = lib;
    c->k_search_r = k;
    c->rlib_epoch = e;
    c->reg = true;
    if (log) {
        cudaFuncAttributes fa;
        // a stack frame means the mix did not fit the registers: the kernel still mines, slower
        bool got = cudaFuncGetAttributes(&fa, (const void *)k) == cudaSuccess;
        fprintf(stderr, "powm-cuda: GPU %d: the kernel of epoch %d loaded in %.1f s, %d registers, %d B of stack\n",
                c->dev, PMC_EPOCH_FIRST + e,
                std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count(), got ? fa.numRegs : -1,
                got ? (int)fa.localSizeBytes : -1);
    }
    return "";
}

// The dynamic shared memory of a block of the packed kernel: a staging area for every warp that reads
// the full DAG, nothing when none does (the L1 cache keeps that memory then).
static size_t smem_reg(const Ctx *c, int tpb) {
    return (size_t)pmr_slots((uint32_t)tpb / 32, c->full8, c->mem) * c->rows * PMR_STAGE_STRIDE * sizeof(uint32_t);
}
#else
static void unload_reg(Ctx *) {}
static size_t smem_reg(const Ctx *, int) { return 0; }  // no packed kernel in this build, reg is never set
#endif

static size_t smem_for(int tpb) { return (size_t)tpb * MHF_MIX_STRIDE * sizeof(uint32_t); }

// Every search launch goes through here, the tuning's too: it has to measure the kernel that mines.
static cudaError_t launch_search(Ctx *c, cudaStream_t s, int blocks, int tpb, uint64_t start, uint32_t pt) {
#ifdef POWM_EPOCH_PACK
    if (c->reg) {
        uint8_t *one = nullptr;
        void *args[] = {&c->header, &c->target, &start,   &pt,    &c->dag,   &c->cdag, &c->full8,
                        &c->rows,   &c->items,  &c->hits, &c->count, &one,   &c->mem,  &c->next};
        // the kernel hands the nonces of the launch out from this counter
        cudaError_t e = cudaMemsetAsync(c->next, 0, sizeof(unsigned long long), s);
        if (e != cudaSuccess) return e;
        return cudaLaunchKernel((const void *)c->k_search_r, dim3(blocks), dim3(tpb), args, smem_reg(c, tpb), s);
    }
#endif
    if (!c->special) {
        k_search_c<<<blocks, tpb, smem_for(tpb), s>>>(c->header, c->target, start, pt, c->dag, c->cdag, c->full8,
                                                      c->items, c->hits, c->count);
        return cudaGetLastError();
    }
#ifdef POWM_NVRTC
    void *args[] = {&c->header, &c->target, &start, &pt, &c->dag, &c->items, &c->hits, &c->count};
    return cudaLaunchKernel((const void *)c->k_search_e, dim3(blocks), dim3(tpb), args, smem_for(tpb), s);
#else
    return cudaErrorInvalidValue; // special is never set without POWM_NVRTC
#endif
}

static cudaError_t launch_one(Ctx *c, uint8_t *header, uint64_t nonce) {
#ifdef POWM_EPOCH_PACK
    if (c->reg) {
        // the search kernel itself, one block of one warp, every thread on this nonce (search_reg.cuh)
        uint32_t pt = 1;
        void *args[] = {&header,  &c->target, &nonce,   &pt,       &c->dag,   &c->cdag, &c->full8,
                        &c->rows, &c->items,  &c->hits, &c->count, &c->out32, &c->mem,  &c->next};
        return cudaLaunchKernel((const void *)c->k_search_r, dim3(1), dim3(32), args, smem_reg(c, 32), nullptr);
    }
#endif
    if (!c->special) {
        k_one_c<<<1, 32, smem_for(32)>>>(header, nonce, c->dag, c->cdag, c->full8, c->items, c->out32);
        return cudaGetLastError();
    }
#ifdef POWM_NVRTC
    void *args[] = {&header, &nonce, &c->dag, &c->items, &c->out32};
    return cudaLaunchKernel((const void *)c->k_one_e, dim3(1), dim3(32), args, smem_for(32), nullptr);
#else
    return cudaErrorInvalidValue;
#endif
}

extern "C" PMC_API int pmc_abi(void) { return PMC_ABI; }

extern "C" PMC_API int pmc_device_count(void) {
    int n = 0;
    if (cudaGetDeviceCount(&n) != cudaSuccess) return 0;
    return n;
}

extern "C" PMC_API int pmc_device_info(int dev, char *name, int name_cap, uint64_t *mem, int *maj, int *min,
                               int *sms, double *peak) {
    cudaDeviceProp p;
    if (cudaGetDeviceProperties(&p, dev) != cudaSuccess) return 1;
    int khz = 0, bits = 0;
    cudaDeviceGetAttribute(&khz, cudaDevAttrMemoryClockRate, dev);
    cudaDeviceGetAttribute(&bits, cudaDevAttrGlobalMemoryBusWidth, dev);
    if (name && name_cap > 0) snprintf(name, name_cap, "%s", p.name);
    *mem = p.totalGlobalMem;
    *maj = p.major;
    *min = p.minor;
    *sms = p.multiProcessorCount;
    *peak = 2.0 * khz * 1e3 * (bits / 8.0) / 1e9;
    return 0;
}

extern "C" PMC_API void *pmc_create(int dev, char *err, int err_cap) {
    Ctx *c = new Ctx();
    memset(c, 0, sizeof *c);
    c->dev = dev;
    cudaError_t e = cudaSetDevice(dev);
    if (e == cudaSuccess && pmh_wait_blocking()) {
        // Before anything is created on the card (tune.h, pmh_wait_blocking). If the runtime refuses
        // it, the card still mines, only with the old wait.
        if (cudaSetDeviceFlags(cudaDeviceScheduleBlockingSync) != cudaSuccess) cudaGetLastError();
    }
    if (pmh_tune_log_on()) fprintf(stderr, "powm GPU %d: the host waits for a launch %s\n", dev,
                                   pmh_wait_blocking() ? "asleep (blocking sync)" : "as the runtime chooses");
    if (e == cudaSuccess) e = cudaStreamCreateWithFlags(&c->stream, cudaStreamNonBlocking);
    if (e == cudaSuccess) e = cudaMalloc(&c->header, 80);
    if (e == cudaSuccess) e = cudaMalloc(&c->target, 32);
    if (e == cudaSuccess) e = cudaMalloc(&c->out32, 32);
    if (e == cudaSuccess) e = cudaMalloc(&c->hits, PMC_MAX_HITS * sizeof(uint64_t));
    if (e == cudaSuccess) e = cudaMalloc(&c->count, sizeof(uint32_t));
    if (e == cudaSuccess) e = cudaMalloc(&c->next, sizeof(unsigned long long));
    if (e != cudaSuccess) {
        fail(err, err_cap, "pmc_create", e);
        delete c;
        return nullptr;
    }
    return c;
}

extern "C" PMC_API void pmc_destroy(void *p) {
    Ctx *c = (Ctx *)p;
    if (!c) return;
    cudaSetDevice(c->dev);
    unload_epoch(c);
    unload_reg(c);
    cudaFree(c->dag);
    cudaFree(c->cdag);
    cudaFree(c->header);
    cudaFree(c->target);
    cudaFree(c->out32);
    cudaFree(c->hits);
    cudaFree(c->count);
    cudaFree(c->next);
    cudaStreamDestroy(c->stream);
    delete c;
}

// A small decimal number from the environment, -1 when it is not one. Not atoi: glibc 2.38 and newer
// turn it into __isoc23_strtol, and a plugin built there would not load on Ubuntu 22.04 or HiveOS.
static int env_small(const char *v) {
    int n = 0, digits = 0;
    for (; *v >= '0' && *v <= '9' && digits < 4; v++, digits++) n = n * 10 + (*v - '0');
    return digits == 0 || *v ? -1 : n;
}

// POWM_GPU_FULL8=0..8 fixes the share of full DAG reads instead of measuring it; -1 = measure.
static int env_full8() {
    const char *v = getenv("POWM_GPU_FULL8");
    if (!v || !*v) return -1;
    int f = env_small(v);
    return f < 0 || f > 8 ? -1 : f;
}

// POWM_GPU_ROWS=16|8 fixes the staging area of the packed per-epoch kernel instead of measuring it.
static int env_rows() {
    const char *v = getenv("POWM_GPU_ROWS");
    if (!v || !*v) return -1;
    int r = env_small(v);
    return r == 16 || r == 8 ? r : -1;
}

// POWM_GPU_MEM=0..8 fixes the number of memory warps in every 16 (0 = none, every warp the same)
// instead of measuring it; -1 = measure.
static int env_mem() {
    const char *v = getenv("POWM_GPU_MEM");
    if (!v || !*v) return -1;
    int m = env_small(v);
    return m < 0 || m > 8 ? -1 : m;
}

// The grid of the packed kernel with memory warps: one block of 512 threads for every SM, so that the
// warps of an SM are numbered 0-15 and it gets exactly `mem` memory warps; the launch as long as the
// tuning aims for at the rate `hs`.
static void roles_grid(Ctx *c, int sms, double hs) {
    c->tpb = 512;
    c->blocks = sms;
    c->per_thread = pmh_tune_per_thread(hs, 512.0 * sms);
}

// The grid tuning (src/tune.h, the same as the HIP plugin) with a zero target, so nothing is ever found.
// Then the share of full DAG reads at that grid, the grid once more for the share that won and the
// share again among its neighbours. With the packed per-epoch kernel, the size of its staging area
// next, and last the other way to split the work: a few memory warps and the rest computing.
static void autotune(Ctx *c) {
    cudaDeviceProp p;
    cudaGetDeviceProperties(&p, c->dev);
    uint8_t zero[32] = {0}, hdr[80] = {0};
    cudaMemcpy(c->target, zero, 32, cudaMemcpyHostToDevice);
    cudaMemcpy(c->header, hdr, 80, cudaMemcpyHostToDevice);
    // one launch of the grid as it is, waited for
    auto launch = [&]() {
        cudaMemsetAsync(c->count, 0, 4, c->stream);
        if (launch_search(c, c->stream, c->blocks, c->tpb, 1ull << 40, c->per_thread) != cudaSuccess) return false;
        return cudaStreamSynchronize(c->stream) == cudaSuccess;
    };
    auto grid = [&]() {
        PmhGrid g = pmh_autotune(
            c->dev, p.multiProcessorCount,
            [&](int tpb, int blocks, uint32_t pt) {
                cudaMemsetAsync(c->count, 0, 4, c->stream);
                if (launch_search(c, c->stream, blocks, tpb, 1ull << 40, pt) != cudaSuccess) return false;
                return cudaStreamSynchronize(c->stream) == cudaSuccess;
            },
            // the generic kernel keeps the mix in shared memory, the packed one only its staging areas
            [&](int tpb) {
                return c->reg ? smem_reg(c, tpb) <= c->smem_max : smem_for(tpb) <= (size_t)p.sharedMemPerBlock;
            },
            c->reg);
        c->tpb = g.tpb;
        c->blocks = g.blocks;
        c->per_thread = g.per_thread;
    };
    const bool roles_ok = c->reg && c->dag && c->cdag && c->smem_max >= 32 * PMR_STAGE_STRIDE * sizeof(uint32_t);
    const int rows_forced = env_rows(), forced = env_full8(), mem_forced = roles_ok ? env_mem() : -1;
    if (mem_forced > 0) {
        // memory warps as asked: only the length of the launch is measured
        c->full8 = 0;
        c->rows = 32;
        c->mem = (uint32_t)mem_forced;
        roles_grid(c, p.multiProcessorCount, 1e6);
        double r = pmh_tune_rate(512.0 * c->blocks * c->per_thread, launch);
        if (r > 0) {
            roles_grid(c, p.multiProcessorCount, r);
            return;
        }
        fprintf(stderr, "powm-cuda: GPU %d: POWM_GPU_MEM=%d does not run on this card, it is tuned as usual\n", c->dev,
                mem_forced);
        c->mem = 0;
        c->rows = 16;
    }
    if (c->reg && rows_forced > 0) c->rows = (uint32_t)rows_forced;
    grid();
    // The per-epoch kernels of the Pascal/Volta plugin read the full DAG only; without a full DAG full8 stays 0.
    if (c->special || !c->dag || !c->cdag) return;
    if (forced >= 0) {
        c->full8 = (uint32_t)forced;
        if (forced != 8) grid();
        return;
    }
    double best = 0, full = 0;
    // the best share at the grid as it is: every share, or `around` and its two neighbours
    auto share = [&](int around) {
        return pmh_tune_full8(
            c->dev, (double)c->blocks * c->tpb * c->per_thread,
            [&](uint32_t f) {
                c->full8 = f;
                return launch();
            },
            &best, &full, around);
    };
    uint32_t f8 = share(-1);
    const double full_only = full;
    c->full8 = f8;
    if (f8 != 8) {
        // the grid for the share that won, then the share once more among its neighbours at that grid
        const int tpb = c->tpb, blocks = c->blocks;
        grid();
        if (c->tpb != tpb || c->blocks != blocks) {
            uint32_t f2 = share((int)f8);
            c->full8 = f2;
            if (f2 != f8) {
                f8 = f2;
                grid();
            }
        }
    }
    // The staging area of the packed kernel: 16 rows against 8 at the grid and share found, both measured
    // now, one after the other. Nothing to choose when no read is full — there is no staging area then.
    if (c->reg && rows_forced < 0 && f8 != 0) {
        c->rows = 16;
        uint32_t f16 = share((int)f8);
        const double r16 = best;
        c->rows = 8;
        uint32_t f8r = share((int)f8);
        const double r8 = best;
        if (pmh_tune_log_on())
            fprintf(stderr, "powm tune GPU %d: staging 16 rows %.1f kH/s, 8 rows %.1f kH/s\n", c->dev, r16 / 1e3,
                    r8 / 1e3);
        if (r8 > r16 * 1.01) {
            f8 = f8r;
            c->full8 = f8;
            if (f8 != 0) grid();  // at 0 the staging area is gone and so is the difference
            best = r8;
        } else {
            c->rows = 16;
            f8 = f16;
            best = r16;
        }
        c->full8 = f8;
    }
    // Memory warps against the best setting with every warp the same: 1, 2, 3, ... of 16 until the rate
    // has fallen twice. They must win by 1 % to be taken. Not tried when the share or the rows were fixed
    // by hand, or with POWM_GPU_MEM=0.
    if (roles_ok && mem_forced < 0 && rows_forced < 0) {
        const int tpb = c->tpb, blocks = c->blocks;
        const uint32_t per_thread = c->per_thread, rows = c->rows;
        c->full8 = 0;
        c->rows = 32;
        roles_grid(c, p.multiProcessorCount, best > 0 ? best : 1e6);
        double top = 0, prev = 0;
        uint32_t top_mem = 0;
        int falls = 0;
        for (uint32_t m = 1; m <= 8 && falls < 2; m++) {
            c->mem = m;
            double r = pmh_tune_rate(512.0 * c->blocks * c->per_thread, launch);
            if (pmh_tune_log_on()) {
                if (r < 0)
                    fprintf(stderr, "powm tune GPU %d: %u memory warps of 16 failed\n", c->dev, m);
                else
                    fprintf(stderr, "powm tune GPU %d: %u memory warps of 16  %.1f kH/s\n", c->dev, m, r / 1e3);
            }
            if (r < 0) break;
            falls = r < prev ? falls + 1 : 0;
            prev = r;
            if (r > top) top = r, top_mem = m;
        }
        if (top > best * 1.01) {
            c->mem = top_mem;
            roles_grid(c, p.multiProcessorCount, top);
            fprintf(stderr, "powm-cuda: GPU %d: %u of 16 warps read the full DAG, the others the compact one "
                            "(%.0f kH/s, full reads only %.0f kH/s)\n", c->dev, top_mem, top / 1e3, full_only / 1e3);
            return;
        }
        c->mem = 0;
        c->full8 = f8;
        c->rows = rows;
        c->tpb = tpb;
        c->blocks = blocks;
        c->per_thread = per_thread;
    }
    if (f8 != 8)
        fprintf(stderr, "powm-cuda: GPU %d: %u of 8 DAG reads full, the rest compact (%.0f kH/s, full reads only "
                        "%.0f kH/s)\n", c->dev, f8, best / 1e3, full_only / 1e3);
}

extern "C" PMC_API int pmc_set_epoch(void *p, const uint32_t *cache, uint32_t cache_words,
                             uint32_t dataset_items, const uint8_t *ops, char *err, int err_cap) {
    Ctx *c = (Ctx *)p;
    TRY(cudaSetDevice(c->dev), "cudaSetDevice");
    c->epoch_ready = false;
    // The compact DAG first (a quarter of the size), then the full one if it still fits: without it
    // the card mines on compact reads alone.
    size_t cneed = (size_t)dataset_items * MH_COMPACT_WORDS * 4;
    if (cneed != c->cdag_bytes) {
        if (c->cdag) cudaFree(c->cdag);
        if (c->dag) cudaFree(c->dag);
        c->cdag = c->dag = nullptr;
        c->cdag_bytes = c->dag_bytes = 0;
        TRY(cudaMalloc(&c->cdag, cneed), "the DAG does not fit in VRAM");
        c->cdag_bytes = cneed;
    }
    size_t need = (size_t)dataset_items * DAG_ITEM_BYTES;
    if (need != c->dag_bytes) {
        if (c->dag) cudaFree(c->dag);
        c->dag = nullptr;
        c->dag_bytes = 0;
        if (cudaMalloc(&c->dag, need) == cudaSuccess) {
            c->dag_bytes = need;
        } else {
            cudaGetLastError();
            c->dag = nullptr;
        }
    }
    c->full8 = c->dag ? 8u : 0u;
    MhMathOp mops[RANDMATH_OPS];
    for (int i = 0; i < RANDMATH_OPS; i++) mops[i] = {ops[i * 3], ops[i * 3 + 1], ops[i * 3 + 2]};
    TRY(cudaMemcpyToSymbol(MH_OPS, mops, sizeof mops), "RANDMATH");
    uint32_t *d_cache = nullptr;
    TRY(cudaMalloc(&d_cache, (size_t)cache_words * 4), "cache");
    cudaError_t e = cudaMemcpy(d_cache, cache, (size_t)cache_words * 4, cudaMemcpyHostToDevice);
    if (e == cudaSuccess) {
        k_dag_build2<<<(dataset_items + 127) / 128, 128>>>(d_cache, cache_words / CACHE_ITEM_WORDS, c->dag,
                                                           c->cdag, dataset_items);
        e = cudaDeviceSynchronize();
        if (e == cudaSuccess) e = cudaGetLastError();
    }
    cudaFree(d_cache);
    if (e != cudaSuccess) return fail(err, err_cap, "building the DAG", e);
    c->items = mh_fastmod_init(dataset_items);
    c->special = false;
#ifdef POWM_NVRTC
    if (c->dag && env_on("POWM_GPU_SPECIALIZE", true)) {
        std::string why = load_epoch(c, ops, env_on("POWM_GPU_TUNE_LOG", false));
        if (!why.empty())
            fprintf(stderr, "powm-cuda: GPU %d: the per-epoch kernel is not available (%s), the generic one mines\n",
                    c->dev, why.c_str());
    }
#endif
    c->reg = false;
    c->rows = 16;
    c->mem = 0;
#ifdef POWM_EPOCH_PACK
    {
        const char *k = getenv("POWM_GPU_KERNEL");  // POWM_GPU_KERNEL=generic: never the packed kernel
        if (!(k && strcmp(k, "generic") == 0)) {
            std::string why = load_reg(c, ops, pmh_tune_log_on());
            if (!why.empty())
                fprintf(stderr, "powm-cuda: GPU %d: the generic kernel mines, it is slower (%s)\n", c->dev,
                        why.c_str());
        }
    }
#endif
    autotune(c);
    c->epoch_ready = true;
    c->job_ready = false;
    return 0;
}

extern "C" PMC_API int pmc_set_job(void *p, const uint8_t *header80, const uint8_t *target32, char *err,
                           int err_cap) {
    Ctx *c = (Ctx *)p;
    TRY(cudaSetDevice(c->dev), "cudaSetDevice");
    TRY(cudaMemcpyAsync(c->header, header80, 80, cudaMemcpyHostToDevice, c->stream), "header");
    TRY(cudaMemcpyAsync(c->target, target32, 32, cudaMemcpyHostToDevice, c->stream), "target");
    TRY(cudaStreamSynchronize(c->stream), "sync");
    c->job_ready = true;
    return 0;
}

extern "C" PMC_API int pmc_search(void *p, uint64_t start, uint64_t *out, uint32_t max_out,
                          uint32_t *found, uint64_t *hashes, char *err, int err_cap) {
    Ctx *c = (Ctx *)p;
    *found = 0;
    *hashes = 0;
    if (!c->epoch_ready || !c->job_ready) {
        if (err && err_cap > 0) snprintf(err, err_cap, "the epoch or the work is not set");
        return 1;
    }
    TRY(cudaSetDevice(c->dev), "cudaSetDevice");
    TRY(cudaMemsetAsync(c->count, 0, 4, c->stream), "memset");
    TRY(launch_search(c, c->stream, c->blocks, c->tpb, start, c->per_thread), "k_search");
    uint32_t n = 0;
    TRY(cudaMemcpyAsync(&n, c->count, 4, cudaMemcpyDeviceToHost, c->stream), "count");
    TRY(cudaStreamSynchronize(c->stream), "sync");
    if (n > PMC_MAX_HITS) n = PMC_MAX_HITS;
    if (n > max_out) n = max_out;
    if (n > 0) {
        TRY(cudaMemcpy(out, c->hits, n * sizeof(uint64_t), cudaMemcpyDeviceToHost), "hits");
    }
    *found = n;
    *hashes = (uint64_t)c->blocks * c->tpb * c->per_thread;
    return 0;
}

extern "C" PMC_API int pmc_hash(void *p, const uint8_t *header80, uint64_t nonce, uint8_t *out32,
                        char *err, int err_cap) {
    Ctx *c = (Ctx *)p;
    TRY(cudaSetDevice(c->dev), "cudaSetDevice");
    uint8_t *d_h = nullptr;
    TRY(cudaMalloc(&d_h, 80), "malloc");
    cudaError_t e = cudaMemcpy(d_h, header80, 80, cudaMemcpyHostToDevice);
    if (e == cudaSuccess) {
        e = launch_one(c, d_h, nonce);
        if (e == cudaSuccess) e = cudaDeviceSynchronize();
    }
    if (e == cudaSuccess) e = cudaMemcpy(out32, c->out32, 32, cudaMemcpyDeviceToHost);
    cudaFree(d_h);
    if (e != cudaSuccess) return fail(err, err_cap, "pmc_hash", e);
    return 0;
}

extern "C" PMC_API void pmc_config(void *p, int *tpb, int *blocks, uint32_t *per_thread) {
    Ctx *c = (Ctx *)p;
    *tpb = c->tpb;
    *blocks = c->blocks;
    *per_thread = c->per_thread;
}
