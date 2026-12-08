// The grid tuning of the GPU plugins — host code shared by the CUDA plugin (plugin/powm_cuda.cu) and the
// HIP plugin (hip/powm_hip.cpp), so that both pick the grid the same way.
//
// A launch is threads per block × blocks × per_thread hashes. The tuning picks the grid with the best
// throughput, then per_thread so that one launch takes ~PMH_TUNE_TARGET_S: enough to make the launch
// overhead negligible, little enough that the card switches to a new block quickly.
//
// Every time is taken by the host clock around a launch and its synchronisation, not by GPU events. A
// host time can come out too long (the thread was descheduled), never too short, so a busy CPU can
// make the tuning pick a slower grid but never a launch that runs for minutes. With GPU events, one
// measurement under 22 busy CPU threads came out ~2000× too fast on an RX 6800 and the tuning picked
// 58 million hashes per launch — about two minutes on that card.
//
// After the choice, real launches are timed again and the launch is cut down until it fits
// PMH_TUNE_MAX_S; a measurement that slipped through is caught there.
//
// PMH_TUNE_MAX_S is not the aim, it is the ceiling, and it must leave room for a big grid at one hash
// per thread: an RX 6800 needs 960×128 threads in flight to hide the DAG latency, and that launch takes
// ~0.24 s. With a 0.1 s ceiling the tuning fell back to 240×128 and the card lost 15 %. A new job waits
// for the launch in flight, so 0.5 s costs at most ~1 % of a 30 s block.
#pragma once

#include <algorithm>
#include <chrono>
#include <cstdint>

static const double PMH_TUNE_TARGET_S = 0.050;  // the aim for one launch
static const double PMH_TUNE_MAX_S = 0.500;     // the most a launch may take after tuning

struct PmhGrid {
    int tpb, blocks;
    uint32_t per_thread;
};

// run(tpb, blocks, per_thread) makes one launch, waits for it and returns false on an error. fits(tpb)
// says whether a block of that size fits the card (shared memory). units = SMs or CUs.
template <class Run, class Fits>
PmhGrid pmh_autotune(int units, Run run, Fits fits) {
    using clk = std::chrono::steady_clock;
    // seconds of one launch: the fastest of `reps` (a descheduled thread only adds time); <0 = an error
    auto timed = [&](int tpb, int blocks, uint32_t pt, int reps) {
        double best = -1;
        for (int i = 0; i < reps; i++) {
            clk::time_point t0 = clk::now();
            if (!run(tpb, blocks, pt)) return -1.0;
            double s = std::chrono::duration<double>(clk::now() - t0).count();
            if (best < 0 || s < best) best = s;
        }
        return best;
    };
    if (units < 1) units = 1;
    PmhGrid g = {64, units * 4, 1};
    run(g.tpb, g.blocks, 1);  // warm-up
    double s0 = timed(g.tpb, g.blocks, 1, 3);
    double est = s0 > 0 ? (double)g.blocks * g.tpb / s0 : 1e5;
    const int TPB[] = {32, 64, 128, 256};
    const int BPS[] = {1, 2, 4, 8, 16, 32};
    double best = 0;
    for (int tpb : TPB) {
        if (!fits(tpb)) continue;
        for (int bps : BPS) {
            int blocks = units * bps;
            double threads = (double)blocks * tpb;
            // A grid whose single hash per thread already takes longer than a whole launch may is no
            // use: per_thread cannot go below 1.
            if (threads / std::max(est, best) > PMH_TUNE_MAX_S) continue;
            uint32_t pt = (uint32_t)std::max(1.0, est * 0.02 / threads);  // ~20 ms of work
            double s = timed(tpb, blocks, pt, 2);
            if (s <= 0) continue;
            double hs = threads * pt / s;
            if (hs > best * 1.01) {
                best = hs;
                g.tpb = tpb;
                g.blocks = blocks;
            }
        }
    }
    if (best <= 0) best = est;
    double threads = (double)g.tpb * g.blocks;
    g.per_thread = (uint32_t)std::max(1.0, best * PMH_TUNE_TARGET_S / threads);
    // The check with real launches: while one takes too long, cut per_thread (then the grid) to fit.
    for (int i = 0; i < 8; i++) {
        double s = timed(g.tpb, g.blocks, g.per_thread, 3);
        if (s < 0 || s <= PMH_TUNE_MAX_S) break;
        if (g.per_thread > 1) {
            g.per_thread = (uint32_t)std::max(1.0, g.per_thread * PMH_TUNE_TARGET_S / s);
        } else if (g.blocks > units) {
            g.blocks = std::max(units, (int)(g.blocks * PMH_TUNE_TARGET_S / s));
        } else {
            break;  // one hash per thread on one block per unit: nothing smaller to try
        }
    }
    return g;
}
