// libpowm-hip / powm-hip.dll — the GPU plugin for AMD cards (RDNA, wave32). The same C interface as the
// CUDA plugin (plugin/powm_cuda.h), so the miner loads it with --cuda-lib and checks it the same way.
//
// The kernels are the shared sources in ../src compiled by hipcc into a code object (kernels.hip); this
// file is only the host: it loads the AMD runtime at run time (amdhip64 on Windows, libamdhip64 on
// Linux), puts the code object on the card and mirrors what plugin/powm_cuda.cu does — the DAG, the
// grid tuning, the search. It links against nothing from ROCm, so one build runs with the runtime that
// comes with the AMD driver.
//
// POWM_HIP_RUNTIME=<absolute path> overrides which runtime library is loaded.
#define __HIP_PLATFORM_AMD__
#include <hip/hip_runtime_api.h>

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <mutex>

#ifdef _WIN32
#include <windows.h>
#else
#include <dlfcn.h>
#endif

#include "../plugin/powm_cuda.h"
#include "kernels_blob.h"  // const unsigned char pmh_code[]; unsigned int pmh_code_len — built by build.sh
#include "layout.h"

namespace {

// ---------------------------------------------------------------- the runtime, loaded at run time

#define HIP_FUNCS(X)                                                                                  \
    X(hipInit, hipError_t, (unsigned))                                                                \
    X(hipGetDeviceCount, hipError_t, (int *))                                                         \
    X(hipSetDevice, hipError_t, (int))                                                                \
    X(hipDeviceGetName, hipError_t, (char *, int, hipDevice_t))                                       \
    X(hipDeviceTotalMem, hipError_t, (size_t *, hipDevice_t))                                         \
    X(hipDeviceGetAttribute, hipError_t, (int *, hipDeviceAttribute_t, int))                          \
    X(hipGetErrorString, const char *, (hipError_t))                                                  \
    X(hipGetLastError, hipError_t, (void))                                                            \
    X(hipStreamCreateWithFlags, hipError_t, (hipStream_t *, unsigned))                                \
    X(hipStreamDestroy, hipError_t, (hipStream_t))                                                    \
    X(hipStreamSynchronize, hipError_t, (hipStream_t))                                                \
    X(hipDeviceSynchronize, hipError_t, (void))                                                       \
    X(hipMalloc, hipError_t, (void **, size_t))                                                       \
    X(hipFree, hipError_t, (void *))                                                                  \
    X(hipMemcpy, hipError_t, (void *, const void *, size_t, hipMemcpyKind))                           \
    X(hipMemcpyAsync, hipError_t, (void *, const void *, size_t, hipMemcpyKind, hipStream_t))         \
    X(hipMemsetAsync, hipError_t, (void *, int, size_t, hipStream_t))                                 \
    X(hipEventCreate, hipError_t, (hipEvent_t *))                                                     \
    X(hipEventDestroy, hipError_t, (hipEvent_t))                                                      \
    X(hipEventRecord, hipError_t, (hipEvent_t, hipStream_t))                                          \
    X(hipEventSynchronize, hipError_t, (hipEvent_t))                                                  \
    X(hipEventElapsedTime, hipError_t, (float *, hipEvent_t, hipEvent_t))                             \
    X(hipModuleLoadData, hipError_t, (hipModule_t *, const void *))                                   \
    X(hipModuleUnload, hipError_t, (hipModule_t))                                                     \
    X(hipModuleGetFunction, hipError_t, (hipFunction_t *, hipModule_t, const char *))                 \
    X(hipModuleGetGlobal, hipError_t, (hipDeviceptr_t *, size_t *, hipModule_t, const char *))        \
    X(hipModuleLaunchKernel, hipError_t,                                                              \
      (hipFunction_t, unsigned, unsigned, unsigned, unsigned, unsigned, unsigned, unsigned,          \
       hipStream_t, void **, void **))

struct Api {
#define DECL(name, ret, args) ret(*name) args = nullptr;
    HIP_FUNCS(DECL)
#undef DECL
    bool ok = false;
    char why[256] = {0};
};

Api g_api;
std::once_flag g_once;

#ifdef _WIN32
void *open_lib(const char *path) {
    // An absolute path from POWM_HIP_RUNTIME, otherwise only System32 (where the AMD driver puts it) —
    // never the current directory.
    DWORD flags = strchr(path, '\\') || strchr(path, '/') ? LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_DEFAULT_DIRS
                                                          : LOAD_LIBRARY_SEARCH_SYSTEM32;
    return (void *)LoadLibraryExA(path, nullptr, flags);
}
void *sym(void *lib, const char *name) { return (void *)GetProcAddress((HMODULE)lib, name); }
const char *const RUNTIMES[] = {"amdhip64_7.dll", "amdhip64_6.dll"};
#else
void *open_lib(const char *path) { return dlopen(path, RTLD_NOW | RTLD_LOCAL); }
void *sym(void *lib, const char *name) { return dlsym(lib, name); }
// The library path first (a distribution package or ld.so.conf), then where ROCm installs itself —
// the ROCm packages do not always register /opt/rocm/lib with the loader.
const char *const RUNTIMES[] = {"libamdhip64.so.7", "libamdhip64.so.6", "libamdhip64.so",
                                "/opt/rocm/lib/libamdhip64.so.7", "/opt/rocm/lib/libamdhip64.so.6"};
#endif

void load_api() {
    const char *forced = getenv("POWM_HIP_RUNTIME");
    void *lib = nullptr;
    const char *used = nullptr;
    if (forced && *forced) {
        lib = open_lib(forced);
        used = forced;
    } else {
        for (const char *r : RUNTIMES) {
            if ((lib = open_lib(r))) {
                used = r;
                break;
            }
        }
    }
    if (!lib) {
        snprintf(g_api.why, sizeof g_api.why, "the AMD HIP runtime was not found (%s)",
                 forced && *forced ? forced : "is the AMD driver installed?");
        return;
    }
#define BIND(name, ret, args)                                                                  \
    g_api.name = reinterpret_cast<ret(*) args>(sym(lib, #name));                              \
    if (!g_api.name) {                                                                         \
        snprintf(g_api.why, sizeof g_api.why, "%s has no %s (too old?)", used, #name);         \
        return;                                                                                \
    }
    HIP_FUNCS(BIND)
#undef BIND
    hipError_t e = g_api.hipInit(0);
    if (e != hipSuccess) {
        snprintf(g_api.why, sizeof g_api.why, "hipInit: %s", g_api.hipGetErrorString(e));
        return;
    }
    g_api.ok = true;
}

Api *api() {
    std::call_once(g_once, load_api);
    return g_api.ok ? &g_api : nullptr;
}

// ---------------------------------------------------------------- the context

struct Ctx {
    int dev;
    hipModule_t mod;
    hipFunction_t k_search, k_one, k_dag_build;
    hipDeviceptr_t ops;  // MH_OPS in the code object's constant memory
    hipStream_t stream;
    uint32_t *dag;
    size_t dag_bytes;
    PmhFastMod items;
    uint8_t *header, *target, *out32;
    uint64_t *hits;
    uint32_t *count;
    int tpb, blocks;
    uint32_t per_thread;
    int smem_max;
    bool epoch_ready, job_ready;
};

int fail(char *err, int cap, const char *what, hipError_t e) {
    if (err && cap > 0) snprintf(err, cap, "%s: %s", what, g_api.ok ? g_api.hipGetErrorString(e) : "?");
    return (int)e == 0 ? 1 : (int)e;
}
#define TRY(x, what)                                                \
    do {                                                            \
        hipError_t e_ = (x);                                        \
        if (e_ != hipSuccess) return fail(err, err_cap, what, e_);  \
    } while (0)

size_t smem_for(int tpb) { return (size_t)tpb * PMH_MIX_STRIDE * sizeof(uint32_t); }

hipError_t launch_search(Ctx *c, uint64_t start, int tpb, int blocks, uint32_t per_thread) {
    Api *a = &g_api;
    PmhFastMod items = c->items;
    void *args[] = {&c->header, &c->target, &start, &per_thread, &c->dag, &items, &c->hits, &c->count};
    return a->hipModuleLaunchKernel(c->k_search, (unsigned)blocks, 1, 1, (unsigned)tpb, 1, 1,
                                    (unsigned)smem_for(tpb), c->stream, args, nullptr);
}

// One grid measurement: it returns H/s.
double measure(Ctx *c, int tpb, int blocks, uint32_t per_thread) {
    Api *a = &g_api;
    hipEvent_t t0, t1;
    if (a->hipEventCreate(&t0) != hipSuccess) return 0;
    if (a->hipEventCreate(&t1) != hipSuccess) {
        a->hipEventDestroy(t0);
        return 0;
    }
    a->hipMemsetAsync(c->count, 0, 4, c->stream);
    a->hipEventRecord(t0, c->stream);
    hipError_t e = launch_search(c, 1ull << 40, tpb, blocks, per_thread);
    a->hipEventRecord(t1, c->stream);
    a->hipEventSynchronize(t1);
    float ms = 0;
    a->hipEventElapsedTime(&ms, t0, t1);
    a->hipEventDestroy(t0);
    a->hipEventDestroy(t1);
    if (e != hipSuccess || ms <= 0) return 0;
    return (double)blocks * tpb * per_thread / (ms / 1000.0);
}

// The same tuning as the CUDA plugin: threads per block x blocks per CU with a zero target, ~20 ms per
// measurement, then per_thread for ~50 ms per launch.
void autotune(Ctx *c) {
    Api *a = &g_api;
    int cu = 0;
    a->hipDeviceGetAttribute(&cu, hipDeviceAttributeMultiprocessorCount, c->dev);
    if (cu <= 0) cu = 1;
    uint8_t zero[32] = {0}, hdr[80] = {0};
    a->hipMemcpy(c->target, zero, 32, hipMemcpyHostToDevice);
    a->hipMemcpy(c->header, hdr, 80, hipMemcpyHostToDevice);
    measure(c, 64, cu * 4, 1);  // warm-up
    double est = measure(c, 64, cu * 4, 1);
    if (est <= 0) est = 1e5;
    const int TPB[] = {32, 64, 128, 256};
    const int BPS[] = {1, 2, 4, 8, 16, 32};
    double best = 0;
    c->tpb = 64;
    c->blocks = cu * 4;
    for (int tpb : TPB) {
        if (c->smem_max > 0 && smem_for(tpb) > (size_t)c->smem_max) continue;
        for (int bps : BPS) {
            int blocks = cu * bps;
            double threads = (double)blocks * tpb;
            uint32_t pt = (uint32_t)(est * 0.02 / threads);
            if (pt < 1) pt = 1;
            double hs = measure(c, tpb, blocks, pt);
            if (hs > best * 1.01) {
                best = hs;
                c->tpb = tpb;
                c->blocks = blocks;
            }
        }
    }
    uint32_t pt = (uint32_t)(best * 0.05 / ((double)c->tpb * c->blocks));
    c->per_thread = pt < 1 ? 1 : pt;
}

void free_ctx(Ctx *c) {
    Api *a = &g_api;
    if (c->dag) a->hipFree(c->dag);
    if (c->header) a->hipFree(c->header);
    if (c->target) a->hipFree(c->target);
    if (c->out32) a->hipFree(c->out32);
    if (c->hits) a->hipFree(c->hits);
    if (c->count) a->hipFree(c->count);
    if (c->stream) a->hipStreamDestroy(c->stream);
    if (c->mod) a->hipModuleUnload(c->mod);
    delete c;
}

}  // namespace

extern "C" PMC_API int pmc_abi(void) { return PMC_ABI; }

extern "C" PMC_API int pmc_device_count(void) {
    Api *a = api();
    if (!a) return 0;  // no AMD runtime: no AMD card (the miner then reports "no supported card")
    int n = 0;
    if (a->hipGetDeviceCount(&n) != hipSuccess) return 0;
    return n;
}

extern "C" PMC_API int pmc_device_info(int dev, char *name, int name_cap, uint64_t *mem, int *maj, int *min,
                                       int *sms, double *peak) {
    Api *a = api();
    if (!a) return 1;
    char buf[256] = {0};
    if (a->hipDeviceGetName(buf, sizeof buf - 1, dev) != hipSuccess) return 1;
    size_t total = 0;
    a->hipDeviceTotalMem(&total, dev);
    int khz = 0, bits = 0;
    *maj = *min = *sms = 0;
    a->hipDeviceGetAttribute(maj, hipDeviceAttributeComputeCapabilityMajor, dev);
    a->hipDeviceGetAttribute(min, hipDeviceAttributeComputeCapabilityMinor, dev);
    a->hipDeviceGetAttribute(sms, hipDeviceAttributeMultiprocessorCount, dev);
    a->hipDeviceGetAttribute(&khz, hipDeviceAttributeMemoryClockRate, dev);
    a->hipDeviceGetAttribute(&bits, hipDeviceAttributeMemoryBusWidth, dev);
    if (name && name_cap > 0) snprintf(name, name_cap, "%s", buf);
    *mem = total;
    *peak = 2.0 * khz * 1e3 * (bits / 8.0) / 1e9;
    return 0;
}

extern "C" PMC_API void *pmc_create(int dev, char *err, int err_cap) {
    Api *a = api();
    if (!a) {
        if (err && err_cap > 0) snprintf(err, err_cap, "%s", g_api.why);
        return nullptr;
    }
    Ctx *c = new Ctx();
    memset(c, 0, sizeof *c);
    c->dev = dev;
    const char *what = "hipSetDevice";
    hipError_t e = a->hipSetDevice(dev);
    if (e == hipSuccess) {
        // hipModuleLoadData picks this card's ISA from the bundle; a card that is not in it (wave64
        // GCN/CDNA, or a newer RDNA than the build knows) fails here, not later with a wrong hash.
        what = "this AMD GPU is not supported by this build (RDNA wave32 only)";
        e = a->hipModuleLoadData(&c->mod, pmh_code);
    }
    if (e == hipSuccess) {
        what = "kernels";
        e = a->hipModuleGetFunction(&c->k_search, c->mod, "k_search");
        if (e == hipSuccess) e = a->hipModuleGetFunction(&c->k_one, c->mod, "k_one");
        if (e == hipSuccess) e = a->hipModuleGetFunction(&c->k_dag_build, c->mod, "k_dag_build");
        size_t opsz = 0;
        if (e == hipSuccess) e = a->hipModuleGetGlobal(&c->ops, &opsz, c->mod, "MH_OPS");
        if (e == hipSuccess && opsz != PMH_RANDMATH_OPS * sizeof(PmhMathOp)) e = hipErrorInvalidValue;
    }
    if (e == hipSuccess) {
        what = "pmc_create";
        e = a->hipStreamCreateWithFlags(&c->stream, hipStreamNonBlocking);
    }
    if (e == hipSuccess) e = a->hipMalloc((void **)&c->header, 80);
    if (e == hipSuccess) e = a->hipMalloc((void **)&c->target, 32);
    if (e == hipSuccess) e = a->hipMalloc((void **)&c->out32, 32);
    if (e == hipSuccess) e = a->hipMalloc((void **)&c->hits, PMH_MAX_HITS * sizeof(uint64_t));
    if (e == hipSuccess) e = a->hipMalloc((void **)&c->count, sizeof(uint32_t));
    if (e != hipSuccess) {
        fail(err, err_cap, what, e);
        free_ctx(c);
        return nullptr;
    }
    a->hipDeviceGetAttribute(&c->smem_max, hipDeviceAttributeMaxSharedMemoryPerBlock, dev);
    return c;
}

extern "C" PMC_API void pmc_destroy(void *p) {
    Ctx *c = (Ctx *)p;
    if (!c || !g_api.ok) return;
    g_api.hipSetDevice(c->dev);
    free_ctx(c);
}

extern "C" PMC_API int pmc_set_epoch(void *p, const uint32_t *cache, uint32_t cache_words,
                                     uint32_t dataset_items, const uint8_t *ops, char *err, int err_cap) {
    Ctx *c = (Ctx *)p;
    Api *a = &g_api;
    TRY(a->hipSetDevice(c->dev), "hipSetDevice");
    c->epoch_ready = false;
    size_t need = (size_t)dataset_items * PMH_DAG_ITEM_BYTES;
    if (need != c->dag_bytes) {
        if (c->dag) a->hipFree(c->dag);
        c->dag = nullptr;
        c->dag_bytes = 0;
        TRY(a->hipMalloc((void **)&c->dag, need), "the DAG does not fit in VRAM");
        c->dag_bytes = need;
    }
    PmhMathOp mops[PMH_RANDMATH_OPS];
    for (int i = 0; i < PMH_RANDMATH_OPS; i++) mops[i] = {ops[i * 3], ops[i * 3 + 1], ops[i * 3 + 2]};
    TRY(a->hipMemcpy((void *)c->ops, mops, sizeof mops, hipMemcpyHostToDevice), "RANDMATH");
    uint32_t *d_cache = nullptr;
    TRY(a->hipMalloc((void **)&d_cache, (size_t)cache_words * 4), "cache");
    hipError_t e = a->hipMemcpy(d_cache, cache, (size_t)cache_words * 4, hipMemcpyHostToDevice);
    if (e == hipSuccess) {
        uint32_t cache_items = cache_words / PMH_CACHE_ITEM_WORDS;
        void *args[] = {&d_cache, &cache_items, &c->dag, &dataset_items};
        e = a->hipModuleLaunchKernel(c->k_dag_build, (dataset_items + 127) / 128, 1, 1, 128, 1, 1, 0,
                                     nullptr, args, nullptr);
        if (e == hipSuccess) e = a->hipDeviceSynchronize();
    }
    a->hipFree(d_cache);
    if (e != hipSuccess) return fail(err, err_cap, "building the DAG", e);
    c->items = pmh_fastmod_init(dataset_items);
    autotune(c);
    c->epoch_ready = true;
    c->job_ready = false;
    return 0;
}

extern "C" PMC_API int pmc_set_job(void *p, const uint8_t *header80, const uint8_t *target32, char *err,
                                   int err_cap) {
    Ctx *c = (Ctx *)p;
    Api *a = &g_api;
    TRY(a->hipSetDevice(c->dev), "hipSetDevice");
    TRY(a->hipMemcpyAsync(c->header, header80, 80, hipMemcpyHostToDevice, c->stream), "header");
    TRY(a->hipMemcpyAsync(c->target, target32, 32, hipMemcpyHostToDevice, c->stream), "target");
    TRY(a->hipStreamSynchronize(c->stream), "sync");
    c->job_ready = true;
    return 0;
}

extern "C" PMC_API int pmc_search(void *p, uint64_t start, uint64_t *out, uint32_t max_out, uint32_t *found,
                                  uint64_t *hashes, char *err, int err_cap) {
    Ctx *c = (Ctx *)p;
    Api *a = &g_api;
    *found = 0;
    *hashes = 0;
    if (!c->epoch_ready || !c->job_ready) {
        if (err && err_cap > 0) snprintf(err, err_cap, "the epoch or the work is not set");
        return 1;
    }
    TRY(a->hipSetDevice(c->dev), "hipSetDevice");
    TRY(a->hipMemsetAsync(c->count, 0, 4, c->stream), "memset");
    TRY(launch_search(c, start, c->tpb, c->blocks, c->per_thread), "k_search");
    uint32_t n = 0;
    TRY(a->hipMemcpyAsync(&n, c->count, 4, hipMemcpyDeviceToHost, c->stream), "count");
    TRY(a->hipStreamSynchronize(c->stream), "sync");
    if (n > PMH_MAX_HITS) n = PMH_MAX_HITS;
    if (n > max_out) n = max_out;
    if (n > 0) TRY(a->hipMemcpy(out, c->hits, n * sizeof(uint64_t), hipMemcpyDeviceToHost), "hits");
    *found = n;
    *hashes = (uint64_t)c->blocks * c->tpb * c->per_thread;
    return 0;
}

extern "C" PMC_API int pmc_hash(void *p, const uint8_t *header80, uint64_t nonce, uint8_t *out32, char *err,
                                int err_cap) {
    Ctx *c = (Ctx *)p;
    Api *a = &g_api;
    if (!c->epoch_ready) {
        if (err && err_cap > 0) snprintf(err, err_cap, "the epoch is not set");
        return 1;
    }
    TRY(a->hipSetDevice(c->dev), "hipSetDevice");
    uint8_t *d_h = nullptr;
    TRY(a->hipMalloc((void **)&d_h, 80), "malloc");
    hipError_t e = a->hipMemcpy(d_h, header80, 80, hipMemcpyHostToDevice);
    if (e == hipSuccess) {
        PmhFastMod items = c->items;
        void *args[] = {&d_h, &nonce, &c->dag, &items, &c->out32};
        e = a->hipModuleLaunchKernel(c->k_one, 1, 1, 1, 32, 1, 1, (unsigned)smem_for(32), nullptr, args,
                                     nullptr);
        if (e == hipSuccess) e = a->hipDeviceSynchronize();
    }
    if (e == hipSuccess) e = a->hipMemcpy(out32, c->out32, 32, hipMemcpyDeviceToHost);
    a->hipFree(d_h);
    if (e != hipSuccess) return fail(err, err_cap, "pmc_hash", e);
    return 0;
}

extern "C" PMC_API void pmc_config(void *p, int *tpb, int *blocks, uint32_t *per_thread) {
    Ctx *c = (Ctx *)p;
    *tpb = c->tpb;
    *blocks = c->blocks;
    *per_thread = c->per_thread;
}
