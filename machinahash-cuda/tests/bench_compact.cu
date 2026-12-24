// The compact DAG (mh1_fast.cuh, expand_item): checks it against the proven path and measures the mix
// of full and compact reads on the mainnet profile.
//
//   bench_compact <fixtures-mainnet> [DAG GiB]
//
// 1. the dataset built by k_dag_build2 (through the compact expansion) == the one from k_dag_build,
// 2. the hash of 4 096 nonces with full8 = 0..7 == the hash with full8 = 8 (the kernel that mines now),
// 3. H/s for every full8 over a few grids.
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <vector>

#include "../src/dag.cuh"
#include "../src/mh1.cuh"
#include "../src/mh1_fast.cuh"

#define CHECK(x)                                                                            \
    do {                                                                                    \
        cudaError_t e = (x);                                                                \
        if (e != cudaSuccess) {                                                             \
            fprintf(stderr, "CUDA %s:%d: %s\n", __FILE__, __LINE__, cudaGetErrorString(e)); \
            exit(2);                                                                        \
        }                                                                                   \
    } while (0)

extern __shared__ uint32_t smix[];

__global__ void k_bench(const uint32_t *hdr_g, uint64_t nonce_base, uint32_t per_thread, const uint32_t *dag,
                        const uint32_t *cdag, uint32_t full8, MhFastMod items, uint32_t *sink) {
    uint32_t i = blockIdx.x * blockDim.x + threadIdx.x;
    uint32_t *mix = smix + threadIdx.x * MHF_MIX_STRIDE;
    uint32_t hdr[20];
    for (int k = 0; k < 20; k++) hdr[k] = hdr_g[k];
    uint8_t h[32];
    uint32_t acc = 0;
    for (uint32_t j = 0; j < per_thread; j++) {
        mhf::hash_lane_g(hdr, nonce_base + (uint64_t)i * per_thread + j, dag, items, mix, h, cdag, full8);
        acc = acc * 31u + ((uint32_t)h[0] | (uint32_t)h[1] << 8 | (uint32_t)h[2] << 16 | (uint32_t)h[3] << 24);
    }
    sink[i] = acc;
}

#ifdef MH_EPOCH_OPS
// The experimental kernel with the mix in registers (src/mh1_reg.cuh) — only in a build with the epoch's
// RANDMATH compiled in (-include a header defining MH_EPOCH_OPS, -maxrregcount=128). REG=1 profiles it.
#include "../src/mh1_reg.cuh"
#include "../src/search_reg.cuh"  // k_search_r itself, for ROLES with KERNEL=search
__global__ void k_bench_r(const uint32_t *hdr_g, uint64_t nonce_base, uint32_t per_thread, const uint32_t *dag,
                          const uint32_t *cdag, uint32_t full8, MhFastMod items, uint32_t *sink, uint32_t rows) {
    uint32_t i = blockIdx.x * blockDim.x + threadIdx.x;
    uint32_t hdr[20];
    for (int k = 0; k < 20; k++) hdr[k] = hdr_g[k];
    uint8_t h[32];
    uint32_t acc = 0;
    for (uint32_t j = 0; j < per_thread; j++) {
        mhf::hash_lane_g_r(hdr, nonce_base + (uint64_t)i * per_thread + j, dag, items, h, cdag, full8,
                           rows, smix + (threadIdx.x >> 5) * MHR_STAGE_WORDS(rows));
        acc = acc * 31u + ((uint32_t)h[0] | (uint32_t)h[1] << 8 | (uint32_t)h[2] << 16 | (uint32_t)h[3] << 24);
    }
    sink[i] = acc;
}
#endif

#ifdef MH_EPOCH_OPS
// The experiment with warp roles: `mem` of every 16 warps read the full DAG only (they wait for memory
// and hardly compute), the others take `full8`. Nonces are handed out from a counter, 32 at a time, so a
// warp of either kind takes work as fast as it finishes it. ctl[0] = the counter, ctl[1] = a sum over
// the hashes (order-independent, for the check), ctl[2] = hashes done by the memory warps.
__global__ void k_bench_d(const uint32_t *hdr_g, uint64_t nonce_base, uint64_t total, const uint32_t *dag,
                          const uint32_t *cdag, uint32_t full8, MhFastMod items, unsigned long long *ctl,
                          uint32_t rows, uint32_t mem, uint32_t pat, uint32_t check) {
    const uint32_t w = threadIdx.x >> 5, wpb = blockDim.x >> 5, lane = threadIdx.x & 31u;
    const uint32_t gw0 = blockIdx.x * wpb;
    auto is_mem = [&](uint32_t g) { return pat ? ((g & 15u) < mem) : (((g * mem) & 15u) < mem); };
    const bool m = is_mem(gw0 + w);
    const uint32_t f8 = m ? 8u : full8;
    uint32_t slot = 0;
    for (uint32_t x = 0; x < w; x++) slot += (full8 || is_mem(gw0 + x)) ? 1u : 0u;
    uint32_t *stage = smix + slot * MHR_STAGE_WORDS(rows);
    uint32_t hdr[20];
    for (int k = 0; k < 20; k++) hdr[k] = hdr_g[k];
    uint8_t h[32];
    for (;;) {
        unsigned long long b = 0;
        if (lane == 0) b = atomicAdd(ctl, 32ull);
        b = __shfl_sync(0xffffffffu, b, 0);
        if (b >= total) break;
        mhf::hash_lane_g_r(hdr, nonce_base + b + lane, dag, items, h, cdag, f8, rows, stage);
        if (check)
            atomicAdd(ctl + 1, (unsigned long long)((uint32_t)h[0] | (uint32_t)h[1] << 8 | (uint32_t)h[2] << 16 |
                                                    (uint32_t)h[3] << 24));
        if (m && lane == 0) atomicAdd(ctl + 2, 32ull);
    }
}
// The same sum from the kernel with fixed nonces, for the check.
__global__ void k_bench_rs(const uint32_t *hdr_g, uint64_t nonce_base, const uint32_t *dag, const uint32_t *cdag,
                           MhFastMod items, unsigned long long *ctl, uint32_t rows) {
    uint32_t i = blockIdx.x * blockDim.x + threadIdx.x;
    uint32_t hdr[20];
    for (int k = 0; k < 20; k++) hdr[k] = hdr_g[k];
    uint8_t h[32];
    mhf::hash_lane_g_r(hdr, nonce_base + i, dag, items, h, cdag, 8, rows, smix + (threadIdx.x >> 5) * MHR_STAGE_WORDS(rows));
    atomicAdd(ctl + 1, (unsigned long long)((uint32_t)h[0] | (uint32_t)h[1] << 8 | (uint32_t)h[2] << 16 |
                                            (uint32_t)h[3] << 24));
}
#endif

static std::vector<uint32_t> load_u32(const char *path) {
    FILE *f = fopen(path, "rb");
    if (!f) { fprintf(stderr, "cannot open %s\n", path); exit(2); }
    fseek(f, 0, SEEK_END); long n = ftell(f); fseek(f, 0, SEEK_SET);
    std::vector<uint32_t> v(n / 4);
    if (fread(v.data(), 1, n, f) != (size_t)n) { fprintf(stderr, "short read\n"); exit(2); }
    fclose(f);
    return v;
}

int main(int argc, char **argv) {
    const char *dir = argc > 1 ? argv[1] : "fixtures-mainnet";
    size_t dag_gib = argc > 2 ? (size_t)atoll(argv[2]) : 1;
    cudaDeviceProp prop;
    CHECK(cudaGetDeviceProperties(&prop, 0));
    printf("# compact DAG — %s (sm_%d%d, %d SM)\n", prop.name, prop.major, prop.minor, prop.multiProcessorCount);

    char p[512];
    snprintf(p, sizeof p, "%s/cache.bin", dir);
    auto cache = load_u32(p);
    uint32_t cache_items = cache.size() / CACHE_ITEM_WORDS;
    size_t dag_bytes = dag_gib << 30;
    uint32_t n = (uint32_t)(dag_bytes / DAG_ITEM_BYTES);
    MhFastMod items = mh_fastmod_init(n);
    snprintf(p, sizeof p, "%s/randmath.txt", dir);
    FILE *rf = fopen(p, "r");
    if (!rf) { fprintf(stderr, "no randmath.txt\n"); return 2; }
    MhMathOp ops[RANDMATH_OPS];
    for (int i = 0; i < RANDMATH_OPS; i++) {
        unsigned a, b, c;
        if (fscanf(rf, "%u %u %u", &a, &b, &c) != 3) return 2;
        ops[i] = {(uint8_t)a, (uint8_t)b, (uint8_t)c};
    }
    fclose(rf);
    CHECK(cudaMemcpyToSymbol(MH_OPS, ops, sizeof ops));

    uint32_t *d_cache, *d_dag, *d_dag2, *d_cdag;
    CHECK(cudaMalloc(&d_cache, cache.size() * 4));
    CHECK(cudaMemcpy(d_cache, cache.data(), cache.size() * 4, cudaMemcpyHostToDevice));
    CHECK(cudaMalloc(&d_dag, dag_bytes));
    CHECK(cudaMalloc(&d_dag2, dag_bytes));
    CHECK(cudaMalloc(&d_cdag, (size_t)n * MH_COMPACT_WORDS * 4));
    k_dag_build<<<(n + 127) / 128, 128>>>(d_cache, cache_items, d_dag, n);
    CHECK(cudaDeviceSynchronize());
    cudaEvent_t t0, t1;
    CHECK(cudaEventCreate(&t0));
    CHECK(cudaEventCreate(&t1));
    CHECK(cudaEventRecord(t0));
    k_dag_build2<<<(n + 127) / 128, 128>>>(d_cache, cache_items, d_dag2, d_cdag, n);
    CHECK(cudaEventRecord(t1));
    CHECK(cudaDeviceSynchronize());
    CHECK(cudaGetLastError());
    float ms = 0;
    CHECK(cudaEventElapsedTime(&ms, t0, t1));
    {
        std::vector<uint32_t> a(dag_bytes / 4), b(dag_bytes / 4);
        CHECK(cudaMemcpy(a.data(), d_dag, dag_bytes, cudaMemcpyDeviceToHost));
        CHECK(cudaMemcpy(b.data(), d_dag2, dag_bytes, cudaMemcpyDeviceToHost));
        if (memcmp(a.data(), b.data(), dag_bytes) != 0) {
            printf("FAIL: the dataset through the compact expansion differs\n");
            return 1;
        }
    }
    CHECK(cudaFree(d_dag2));
    CHECK(cudaFree(d_cache));
    printf("1. dataset %zu GiB via the compact expansion == k_dag_build (%u items, built in %.0f ms)\n", dag_gib, n,
           ms);

    uint32_t hdr[20];
    for (int i = 0; i < 20; i++) hdr[i] = 0x9e3779b9u * (i + 1);
    uint32_t *d_hdr;
    CHECK(cudaMalloc(&d_hdr, 80));
    CHECK(cudaMemcpy(d_hdr, hdr, 80, cudaMemcpyHostToDevice));

#ifdef MH_EPOCH_OPS
    {   // the register kernel against the shared-memory one: 64 blocks x 64 threads x 2 hashes, every ratio
        const int VB = 64, VT2 = 64;
        uint32_t *sa, *sb;
        CHECK(cudaMalloc(&sa, VB * VT2 * 4));
        CHECK(cudaMalloc(&sb, VB * VT2 * 4));
        std::vector<uint32_t> ha(VB * VT2), hb(VB * VT2);
        k_bench<<<VB, VT2, (size_t)VT2 * MHF_MIX_STRIDE * 4>>>(d_hdr, 777, 2, d_dag, d_cdag, 8, items, sa);
        CHECK(cudaDeviceSynchronize());
        CHECK(cudaGetLastError());
        CHECK(cudaMemcpy(ha.data(), sa, VB * VT2 * 4, cudaMemcpyDeviceToHost));
        for (int f = 0; f <= 16; f++) {  // full8 0..8 with 16 rows of staging, then 1..8 with 8 rows
            const uint32_t rows = f <= 8 ? 16 : 8, f8 = f <= 8 ? f : f - 8;
            // no staging area at all when nothing is read in full: that is how the plugin launches it
            const size_t sm = f8 == 0 ? 0 : (size_t)(VT2 / 32) * MHR_STAGE_WORDS(rows) * 4;
            k_bench_r<<<VB, VT2, sm>>>(d_hdr, 777, 2, d_dag, d_cdag, f8, items, sb, rows);
            CHECK(cudaDeviceSynchronize());
            CHECK(cudaGetLastError());
            CHECK(cudaMemcpy(hb.data(), sb, VB * VT2 * 4, cudaMemcpyDeviceToHost));
            if (ha != hb) {
                printf("FAIL: the register kernel differs at full8=%u, %u rows\n", f8, rows);
                return 1;
            }
        }
        CHECK(cudaFree(sa));
        CHECK(cudaFree(sb));
        printf("R. register kernel == shared-memory kernel (%d hashes, full8 0..8 with 16 staging rows, 1..8 with 8)\n", VB * VT2 * 2);
    }
#endif

#ifdef MH_EPOCH_OPS
    // ROLES="tpb,blocks per SM,full8,mem,hashes per thread and launch[,seconds[,pattern[,check]]]": the
    // warp-role kernel (k_bench_d), launched for that long.
    if (const char *pf = getenv("ROLES")) {
        int tpb = 512, bps = 1, f = 0, mem = 4, pt = 8, pat = 0, check = 0;
        double secs = 0;
        sscanf(pf, "%d,%d,%d,%d,%d,%lf,%d,%d", &tpb, &bps, &f, &mem, &pt, &secs, &pat, &check);
        const uint32_t rows = getenv("ROWS") ? (uint32_t)atoi(getenv("ROWS")) : 16;
        int blocks = prop.multiProcessorCount * bps;
        int wpb = tpb / 32;
        // staging slots of a block: every warp when the others read in full too, else its memory warps
        int slots = f ? wpb : (wpb * mem + 15) / 16 + (wpb % 16 ? 1 : 0);
        size_t smem = (size_t)slots * MHR_STAGE_WORDS(rows) * 4;
        unsigned long long *ctl;
        CHECK(cudaMalloc(&ctl, 3 * 8));
        CHECK(cudaFuncSetAttribute(k_bench_d, cudaFuncAttributeMaxDynamicSharedMemorySize, (int)smem));
        const uint64_t total = (uint64_t)blocks * tpb * pt;
        if (check) {
            unsigned long long ref[3] = {0, 0, 0}, got[3];
            CHECK(cudaMemcpy(ctl, ref, 24, cudaMemcpyHostToDevice));
            k_bench_rs<<<blocks * (tpb / 64), 64, (size_t)2 * MHR_STAGE_WORDS(rows) * 4>>>(d_hdr, 4242, d_dag, d_cdag, items, ctl, rows);
            CHECK(cudaDeviceSynchronize());
            CHECK(cudaMemcpy(ref, ctl, 24, cudaMemcpyDeviceToHost));
            unsigned long long z[3] = {0, 0, 0};
            CHECK(cudaMemcpy(ctl, z, 24, cudaMemcpyHostToDevice));
            k_bench_d<<<blocks, tpb, smem>>>(d_hdr, 4242, (uint64_t)blocks * tpb, d_dag, d_cdag, f, items, ctl, rows, mem, pat, 1);
            CHECK(cudaDeviceSynchronize());
            CHECK(cudaGetLastError());
            CHECK(cudaMemcpy(got, ctl, 24, cudaMemcpyDeviceToHost));
            printf("ROLES check: sum %llx vs %llx %s, %llu of %llu hashes by memory warps\n", got[1], ref[1],
                   got[1] == ref[1] ? "OK" : "MISMATCH", got[2], (unsigned long long)blocks * tpb);
            if (got[1] != ref[1]) return 1;
        }
        // KERNEL=search: the plugin's own kernel (src/search_reg.cuh) with a target nothing meets
        const bool search_kernel = getenv("KERNEL") && !strcmp(getenv("KERNEL"), "search");
        uint8_t *d_target;
        uint64_t *d_hits;
        uint32_t *d_count;
        CHECK(cudaMalloc(&d_target, 32));
        CHECK(cudaMemset(d_target, 0, 32));
        CHECK(cudaMalloc(&d_hits, 64 * 8));
        CHECK(cudaMalloc(&d_count, 4));
        CHECK(cudaMemset(d_count, 0, 4));
        CHECK(cudaFuncSetAttribute(k_search_r, cudaFuncAttributeMaxDynamicSharedMemorySize, (int)smem));
        std::vector<float> times;
        std::vector<unsigned long long> memh;
        std::vector<double> wall;  // the host clock after every launch: the pauses between launches count
        double total_ms = 0;
        do {
            unsigned long long z[3] = {0, 0, 0};
            CHECK(cudaMemcpy(ctl, z, 24, cudaMemcpyHostToDevice));
            CHECK(cudaEventRecord(t0));
            if (search_kernel)
                k_search_r<<<blocks, tpb, smem>>>((const uint8_t *)d_hdr, d_target, 1000 + times.size(), (uint32_t)pt, d_dag,
                                                  d_cdag, (uint32_t)f, rows, items, d_hits, d_count, nullptr,
                                                  (uint32_t)mem, ctl);
            else
                k_bench_d<<<blocks, tpb, smem>>>(d_hdr, 1000 + times.size(), total, d_dag, d_cdag, f, items, ctl, rows, mem, pat, 0);
            CHECK(cudaEventRecord(t1));
            CHECK(cudaDeviceSynchronize());
            CHECK(cudaGetLastError());
            CHECK(cudaEventElapsedTime(&ms, t0, t1));
            CHECK(cudaMemcpy(z, ctl, 24, cudaMemcpyDeviceToHost));
            times.push_back(ms);
            memh.push_back(z[2]);
            wall.push_back(std::chrono::duration<double>(std::chrono::steady_clock::now().time_since_epoch()).count());
            total_ms += ms;
        } while (total_ms < secs * 1000);
        size_t from = times.size() / 2;
        double meas = 0, mh = 0;
        for (size_t i = from; i < times.size(); i++) meas += times[i], mh += (double)memh[i];
        double done = (double)total * (times.size() - from);
        double by_wall = from > 0 ? done / (wall.back() - wall[from - 1]) : 0;
        printf("ROLES %dx%d full8=%d mem=%d pat=%d rows=%u: %.0f H/s, by the host clock %.0f, %.1f %% by memory warps, launch %.0f ms (%zu launches, the last %zu counted)\n",
               blocks, tpb, f, mem, pat, rows, done / (meas / 1000.0), by_wall, 100.0 * mh / done,
               meas / (times.size() - from), times.size(), times.size() - from);
        return 0;
    }
#endif

    // PROFILE="tpb,blocks per SM,full8,per_thread[,seconds]": one grid, launched for that long (or once) —
    // for ncu and for sustained measurements.
    if (const char *pf = getenv("PROFILE")) {
        int tpb = 64, bps = 4, f = 8, pt = 1;
        double secs = 0;
        sscanf(pf, "%d,%d,%d,%d,%lf", &tpb, &bps, &f, &pt, &secs);
        size_t smem = (size_t)tpb * MHF_MIX_STRIDE * 4;
        int blocks = prop.multiProcessorCount * bps;
        uint32_t *sink;
        CHECK(cudaMalloc(&sink, (size_t)blocks * tpb * 4));
        std::vector<float> times;
        double total_ms = 0;
        const uint32_t rows = getenv("ROWS") && atoi(getenv("ROWS")) == 8 ? 8 : 16;  // staging rows of k_bench_r
        do {
            CHECK(cudaEventRecord(t0));
#ifdef MH_EPOCH_OPS
            if (getenv("REG"))
                k_bench_r<<<blocks, tpb, f == 0 ? 0 : (size_t)(tpb / 32) * MHR_STAGE_WORDS(rows) * 4>>>(
                    d_hdr, 1000 + times.size(), pt, d_dag, d_cdag, f, items, sink, rows);
            else
#endif
                k_bench<<<blocks, tpb, smem>>>(d_hdr, 1000 + times.size(), pt, d_dag, d_cdag, f, items, sink);
            CHECK(cudaEventRecord(t1));
            CHECK(cudaDeviceSynchronize());
            CHECK(cudaGetLastError());
            CHECK(cudaEventElapsedTime(&ms, t0, t1));
            times.push_back(ms);
            total_ms += ms;
        } while (total_ms < secs * 1000);
        // the second half of the launches counts: the clocks have settled by then
        size_t from = times.size() / 2;
        double meas = 0;
        for (size_t i = from; i < times.size(); i++) meas += times[i];
        printf("PROFILE %dx%d full8=%d pt=%d: %.0f H/s (%zu launches, the last %zu counted)\n", blocks, tpb, f, pt,
               (double)blocks * tpb * pt * (times.size() - from) / (meas / 1000.0), times.size(),
               times.size() - from);
        return 0;
    }

    // 2. equality: 128 blocks × 32 threads × 1 hash
    const int VB = 128, VT = 32;
    uint32_t *d_sink;
    CHECK(cudaMalloc(&d_sink, (size_t)prop.multiProcessorCount * 64 * 256 * 4));
    std::vector<uint32_t> ref(VB * VT), got(VB * VT);
    size_t vsm = (size_t)VT * MHF_MIX_STRIDE * 4;
    k_bench<<<VB, VT, vsm>>>(d_hdr, 777, 1, d_dag, d_cdag, 8, items, d_sink);
    CHECK(cudaDeviceSynchronize());
    CHECK(cudaMemcpy(ref.data(), d_sink, ref.size() * 4, cudaMemcpyDeviceToHost));
    for (uint32_t f = 0; f < 8; f++) {
        k_bench<<<VB, VT, vsm>>>(d_hdr, 777, 1, f == 0 ? nullptr : d_dag, d_cdag, f, items, d_sink);
        CHECK(cudaDeviceSynchronize());
        CHECK(cudaGetLastError());
        CHECK(cudaMemcpy(got.data(), d_sink, got.size() * 4, cudaMemcpyDeviceToHost));
        if (ref != got) {
            printf("FAIL: full8=%u gives other hashes\n", f);
            return 1;
        }
    }
    uint32_t digest = 0x811c9dc5u;  // the same in every build of this file, with or without MH_EPOCH_OPS
    for (uint32_t w : ref) digest = (digest ^ w) * 0x01000193u;
    printf("2. %d nonces: full8 = 0..7 == full8 = 8 (digest %08x)\n\n", VB * VT, digest);

    // 3. speed
    int tpbs[] = {32, 64, 128};
    int bpss[] = {2, 4, 8};
    const char *only = getenv("FULL8");
    printf("%6s %5s %5s %12s\n", "full8", "tpb", "b/SM", "H/s");
    for (uint32_t f = 0; f <= 8; f++) {
        if (only && (uint32_t)atoi(only) != f) continue;
        double best = 0;
        int bt = 0, bb = 0;
        for (int tpb : tpbs)
            for (int bps : bpss) {
                size_t smem = (size_t)tpb * MHF_MIX_STRIDE * 4;
                if (smem > (size_t)prop.sharedMemPerBlockOptin) continue;
                if (smem > 48 * 1024)
                    CHECK(cudaFuncSetAttribute(k_bench, cudaFuncAttributeMaxDynamicSharedMemorySize, (int)smem));
                int blocks = prop.multiProcessorCount * bps;
                // warm-up: the clocks settle under load, and the launch tells how many hashes fill ~1 s
                CHECK(cudaEventRecord(t0));
                k_bench<<<blocks, tpb, smem>>>(d_hdr, 1, 2, d_dag, d_cdag, f, items, d_sink);
                CHECK(cudaEventRecord(t1));
                cudaError_t e = cudaDeviceSynchronize();
                if (e != cudaSuccess) { cudaGetLastError(); continue; }
                CHECK(cudaEventElapsedTime(&ms, t0, t1));
                uint32_t pt = (uint32_t)(2 * 1000.0 / (ms > 0.01f ? ms : 0.01f));
                if (pt < 2) pt = 2;
                if (pt > 400) pt = 400;
                CHECK(cudaEventRecord(t0));
                k_bench<<<blocks, tpb, smem>>>(d_hdr, 1000, pt, d_dag, d_cdag, f, items, d_sink);
                CHECK(cudaEventRecord(t1));
                CHECK(cudaDeviceSynchronize());
                CHECK(cudaEventElapsedTime(&ms, t0, t1));
                double hs = (double)blocks * tpb * pt / (ms / 1000.0);
                if (hs > best) { best = hs; bt = tpb; bb = bps; }
            }
        printf("%6u %5d %5d %12.0f\n", f, bt, bb, best);
        fflush(stdout);
    }
    return 0;
}
