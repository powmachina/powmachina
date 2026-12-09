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
// plugin (CUDA 13, Turing and newer) is built without it: no card there gained enough, and NVRTC
// makes the plugin ~30× larger.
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
#include "powm_cuda.h"

struct Ctx {
    int dev;
    cudaStream_t stream;
    uint32_t *dag;
    size_t dag_bytes;
    MhFastMod items;
    uint8_t *header, *target, *out32;
    uint64_t *hits;
    uint32_t *count;
    int tpb, blocks;
    uint32_t per_thread;
    bool epoch_ready, job_ready;
    // special = the per-epoch kernels are loaded and used instead of the generic ones (POWM_NVRTC).
    bool special;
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

static size_t smem_for(int tpb) { return (size_t)tpb * MHF_MIX_STRIDE * sizeof(uint32_t); }

// Every search launch goes through here, the tuning's too: it has to measure the kernel that mines.
static cudaError_t launch_search(Ctx *c, cudaStream_t s, int blocks, int tpb, uint64_t start, uint32_t pt) {
    if (!c->special) {
        k_search<<<blocks, tpb, smem_for(tpb), s>>>(c->header, c->target, start, pt, c->dag, c->items, c->hits,
                                                    c->count);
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
    if (!c->special) {
        k_one<<<1, 32, smem_for(32)>>>(header, nonce, c->dag, c->items, c->out32);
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
    cudaFree(c->dag);
    cudaFree(c->header);
    cudaFree(c->target);
    cudaFree(c->out32);
    cudaFree(c->hits);
    cudaFree(c->count);
    cudaStreamDestroy(c->stream);
    delete c;
}

// The grid tuning (src/tune.h, the same as the HIP plugin) with a zero target, so nothing is ever found.
static void autotune(Ctx *c) {
    cudaDeviceProp p;
    cudaGetDeviceProperties(&p, c->dev);
    uint8_t zero[32] = {0}, hdr[80] = {0};
    cudaMemcpy(c->target, zero, 32, cudaMemcpyHostToDevice);
    cudaMemcpy(c->header, hdr, 80, cudaMemcpyHostToDevice);
    PmhGrid g = pmh_autotune(
        c->dev, p.multiProcessorCount,
        [&](int tpb, int blocks, uint32_t pt) {
            cudaMemsetAsync(c->count, 0, 4, c->stream);
            if (launch_search(c, c->stream, blocks, tpb, 1ull << 40, pt) != cudaSuccess) return false;
            return cudaStreamSynchronize(c->stream) == cudaSuccess;
        },
        [&](int tpb) { return smem_for(tpb) <= (size_t)p.sharedMemPerBlock; });
    c->tpb = g.tpb;
    c->blocks = g.blocks;
    c->per_thread = g.per_thread;
}

extern "C" PMC_API int pmc_set_epoch(void *p, const uint32_t *cache, uint32_t cache_words,
                             uint32_t dataset_items, const uint8_t *ops, char *err, int err_cap) {
    Ctx *c = (Ctx *)p;
    TRY(cudaSetDevice(c->dev), "cudaSetDevice");
    c->epoch_ready = false;
    size_t need = (size_t)dataset_items * DAG_ITEM_BYTES;
    if (need != c->dag_bytes) {
        if (c->dag) cudaFree(c->dag);
        c->dag = nullptr;
        c->dag_bytes = 0;
        TRY(cudaMalloc(&c->dag, need), "the DAG does not fit in VRAM");
        c->dag_bytes = need;
    }
    MhMathOp mops[RANDMATH_OPS];
    for (int i = 0; i < RANDMATH_OPS; i++) mops[i] = {ops[i * 3], ops[i * 3 + 1], ops[i * 3 + 2]};
    TRY(cudaMemcpyToSymbol(MH_OPS, mops, sizeof mops), "RANDMATH");
    uint32_t *d_cache = nullptr;
    TRY(cudaMalloc(&d_cache, (size_t)cache_words * 4), "cache");
    cudaError_t e = cudaMemcpy(d_cache, cache, (size_t)cache_words * 4, cudaMemcpyHostToDevice);
    if (e == cudaSuccess) {
        k_dag_build<<<(dataset_items + 127) / 128, 128>>>(d_cache, cache_words / CACHE_ITEM_WORDS,
                                                          c->dag, dataset_items);
        e = cudaDeviceSynchronize();
        if (e == cudaSuccess) e = cudaGetLastError();
    }
    cudaFree(d_cache);
    if (e != cudaSuccess) return fail(err, err_cap, "building the DAG", e);
    c->items = mh_fastmod_init(dataset_items);
    c->special = false;
#ifdef POWM_NVRTC
    if (env_on("POWM_GPU_SPECIALIZE", true)) {
        std::string why = load_epoch(c, ops, env_on("POWM_GPU_TUNE_LOG", false));
        if (!why.empty())
            fprintf(stderr, "powm-cuda: GPU %d: the per-epoch kernel is not available (%s), the generic one mines\n",
                    c->dev, why.c_str());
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
