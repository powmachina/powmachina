// The grid tuning of the GPU plugins — host code shared by the CUDA plugin (plugin/powm_cuda.cu) and the
// HIP plugin (hip/powm_hip.cpp), so that both pick the grid the same way.
//
// A launch is threads per block × blocks × per_thread hashes. The tuning picks the grid with the best
// throughput, then per_thread so that one launch takes ~PMH_TUNE_TARGET_S: long enough that the time the
// card stands still between two launches does not matter, short enough that the card switches to a new
// block quickly.
//
// Every time is taken by the host clock around a launch and its synchronisation, not by GPU events. A
// host time can come out too long (the thread was descheduled), never too short, so a busy CPU can
// make the tuning pick a slower grid but never a launch that runs for minutes. With GPU events, one
// measurement under 22 busy CPU threads came out ~2000× too fast on an RX 6800 and the tuning picked
// 58 million hashes per launch — about two minutes on that card.
//
// Three steps:
//   1. A sweep over the grids with short launches; it keeps the best PMH_TUNE_FINALISTS.
//   2. A final between them at the real launch size, measured the way the miner mines: a launch timed
//      by the host clock from before it is issued until the host thread is back after it. The card stands still between two launches while
//      the host thread wakes up — ~10 ms on Windows with 22 busy CPU threads on a Ryzen 5900X — and
//      the sweep does not see that, because it keeps the fastest of its tries. On an RX 6800 the sweep
//      put 240×128 and 960×128 within noise of each other, and in mining one gave 456 kH/s and the other
//      512 kH/s. The rounds alternate between the finalists, the median decides, and when they come
//      within PMH_TUNE_CLOSE of each other two more rounds are added.
//      Finalists within PMH_TUNE_SAME count as equally fast, and then the shorter launch wins if the
//      faster one runs past the target.
//   3. The winner's launch is timed again and cut down until it fits PMH_TUNE_MAX_S; a measurement that
//      slipped through is caught there.
//
// PMH_TUNE_TARGET_S is 0.25 s because of that pause: at 50 ms a 10 ms pause costs ~17 %, at 0.25 s ~4 %.
// A new job waits for the launch in flight, so 0.25 s costs ~0.4 % of a 30 s block on average.
// PMH_TUNE_MAX_S is not the aim, it is the ceiling, and it must leave room for a big grid at one hash per
// thread: 960×128 at one hash per thread takes ~0.24 s on an RX 6800.
//
// POWM_GPU_TUNE_LOG=1 prints every measurement to stderr — what the sweep saw and how the final went.
#pragma once

#include <algorithm>
#include <chrono>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <utility>

static const double PMH_TUNE_TARGET_S = 0.250;  // the aim for one launch
static const double PMH_TUNE_MAX_S = 0.500;     // the most a launch may take after tuning
static const double PMH_TUNE_CLOSE = 0.03;      // finalists closer than this get two more rounds
static const double PMH_TUNE_SAME = 0.01;       // finalists closer than this count as equally fast
static const int PMH_TUNE_FINALISTS = 2;
static const int PMH_TUNE_ROUNDS = 3;
static const int PMH_TUNE_EXTRA_ROUNDS = 2;

struct PmhGrid {
    int tpb, blocks;
    uint32_t per_thread;
};

static inline bool pmh_tune_log_on() {
    const char *v = getenv("POWM_GPU_TUNE_LOG");
    return v && v[0] && !(v[0] == '0' && v[1] == 0);
}

// How the host thread waits for a launch to finish. By default it sleeps until the card is done
// (the runtime's BlockingSync schedule). Left to choose, both runtimes spin a core for the whole launch:
// with HIP on Windows that was ~1 logical CPU per RX 6800 (4 % of a 24-thread Ryzen 5900X) taken from
// lane C, for no speed on the card. POWM_GPU_WAIT=auto leaves the choice to the runtime again.
static inline bool pmh_wait_blocking() {
    const char *v = getenv("POWM_GPU_WAIT");
    return !(v && strcmp(v, "auto") == 0);
}

// per_thread for a launch of ~PMH_TUNE_TARGET_S at the speed hs (H/s), at least 1. Rounded to the
// nearest, not down: 1.9 used to become 1, so a grid ran ~0.13 s launches and met the other finalist,
// at ~0.25 s, with twice the share of the pause between launches.
static inline uint32_t pmh_tune_per_thread(double hs, double threads) {
    double pt = hs * PMH_TUNE_TARGET_S / threads;
    if (pt < 1.5) return 1;
    if (pt > 4.0e9) return 4000000000u;
    return (uint32_t)(pt + 0.5);
}

// run(tpb, blocks, per_thread) makes one launch, waits for it and returns false on an error. fits(tpb)
// says whether a block of that size fits the card (shared memory). units = SMs or CUs; dev only names
// the card in the log. `wide` adds blocks of 512 threads to the sweep — a whole SM in one block for a
// kernel of 128 registers.
template <class Run, class Fits>
PmhGrid pmh_autotune(int dev, int units, Run run, Fits fits, bool wide = false) {
    using clk = std::chrono::steady_clock;
    const bool log = pmh_tune_log_on();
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
    if (log) fprintf(stderr, "powm tune GPU %d: %d units, first estimate %.0f H/s\n", dev, units, est);

    // 1. The sweep.
    struct Cand {
        int tpb, blocks;
        double hs;
    };
    Cand cand[32];  // 5 block sizes x 6 counts at most
    int nc = 0;
    const int TPB[] = {32, 64, 128, 256, 512};
    const int BPS[] = {1, 2, 4, 8, 16, 32};
    double best = 0;
    for (int tpb : TPB) {
        if ((tpb > 256 && !wide) || !fits(tpb)) continue;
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
            if (log)
                fprintf(stderr, "powm tune GPU %d: sweep %dx%dx%u  %.1f ms  %.1f kH/s\n", dev, blocks, tpb,
                        pt, s * 1e3, hs / 1e3);
            if (hs > best) best = hs;
            if (nc < 32) cand[nc++] = {tpb, blocks, hs};
        }
    }
    if (nc == 0) {
        if (log) fprintf(stderr, "powm tune GPU %d: no grid ran, the default one stays\n", dev);
        g.per_thread = pmh_tune_per_thread(est, (double)g.tpb * g.blocks);
        return g;
    }
    // the best first; equal speeds keep the sweep order
    std::stable_sort(cand, cand + nc, [](const Cand &a, const Cand &b) { return a.hs > b.hs; });
    int nf = std::min(nc, PMH_TUNE_FINALISTS);

    // 2. The final, at the real launch size and the way the miner runs it.
    struct Fin {
        int tpb, blocks;
        uint32_t pt;
        double rate[PMH_TUNE_ROUNDS + PMH_TUNE_EXTRA_ROUNDS];
        int n;
        bool failed;
    };
    Fin fin[PMH_TUNE_FINALISTS];
    for (int i = 0; i < nf; i++) {
        double threads = (double)cand[i].tpb * cand[i].blocks;
        fin[i] = {cand[i].tpb, cand[i].blocks, pmh_tune_per_thread(cand[i].hs, threads), {0}, 0, false};
        if (!run(fin[i].tpb, fin[i].blocks, fin[i].pt)) fin[i].failed = true;  // warm-up at this size
    }
    auto median = [](const Fin &f) {
        double v[PMH_TUNE_ROUNDS + PMH_TUNE_EXTRA_ROUNDS];
        int n = 0;
        for (int k = 0; k < f.n && n < PMH_TUNE_ROUNDS + PMH_TUNE_EXTRA_ROUNDS; k++) {
            int j = n++;  // insertion sort: at most five values
            for (; j > 0 && v[j - 1] > f.rate[k]; j--) v[j] = v[j - 1];
            v[j] = f.rate[k];
        }
        if (n == 0) return 0.0;
        return n % 2 ? v[n / 2] : (v[n / 2 - 1] + v[n / 2]) / 2;
    };
    auto round = [&]() {
        for (int i = 0; i < nf; i++) {
            Fin &f = fin[i];
            if (f.failed) continue;
            if (f.n >= PMH_TUNE_ROUNDS + PMH_TUNE_EXTRA_ROUNDS) continue;
            // one launch, from before it is issued to after the host thread is back: what the miner
            // pays per launch, the pause included
            clk::time_point t0 = clk::now();
            if (!run(f.tpb, f.blocks, f.pt)) {
                f.failed = true;
                continue;
            }
            double s = std::chrono::duration<double>(clk::now() - t0).count();
            if (s > 0) f.rate[f.n++] = (double)f.tpb * f.blocks * f.pt / s;
        }
    };
    int win = 0;
    if (nf > 1) {
        for (int r = 0; r < PMH_TUNE_ROUNDS; r++) round();
        auto decide = [&]() {
            int w = -1;
            double m[PMH_TUNE_FINALISTS] = {0};
            for (int i = 0; i < nf; i++) {
                if (fin[i].failed || fin[i].n == 0) continue;
                m[i] = median(fin[i]);
                if (w < 0 || m[i] > m[w]) w = i;
            }
            double second = 0;
            for (int i = 0; i < nf; i++)
                if (i != w && m[i] > second) second = m[i];
            return std::make_pair(w, w >= 0 && second > 0 && m[w] < second * (1 + PMH_TUNE_CLOSE));
        };
        auto d = decide();
        if (d.second) {
            for (int r = 0; r < PMH_TUNE_EXTRA_ROUNDS; r++) round();
            d = decide();
        }
        win = d.first >= 0 ? d.first : 0;
        // Equally fast finalists: when the winner's launch runs past the target, a finalist within
        // PMH_TUNE_SAME of it with a shorter launch takes its place. The rates already hold the pause
        // between launches, so the shorter launch costs nothing measurable, and it leaves the card to
        // the desktop sooner and further from the driver's watchdog (2 s on Windows). An RTX 4080 put
        // 2432x256 (442 ms) 0.4 % ahead of 1216x256 (222 ms).
        if (!fin[win].failed && fin[win].n > 0) {
            auto launch_s = [&](const Fin &f) { return (double)f.tpb * f.blocks * f.pt / median(f); };
            const double top = median(fin[win]);
            for (int i = 0; i < nf; i++) {
                if (i == win || fin[i].failed || fin[i].n == 0) continue;
                if (launch_s(fin[win]) > PMH_TUNE_TARGET_S * 1.2 && median(fin[i]) >= top * (1 - PMH_TUNE_SAME) &&
                    launch_s(fin[i]) < launch_s(fin[win]))
                    win = i;
            }
        }
    }
    if (log) {
        for (int i = 0; i < nf; i++) {
            const Fin &f = fin[i];
            double threads = (double)f.tpb * f.blocks;
            fprintf(stderr, "powm tune GPU %d: final %dx%dx%u (%.0f hashes per launch)", dev, f.blocks, f.tpb,
                    f.pt, threads * f.pt);
            if (f.failed) {
                fprintf(stderr, " failed\n");
                continue;
            }
            for (int k = 0; k < f.n; k++) fprintf(stderr, "  %.1f", f.rate[k] / 1e3);
            if (f.n > 0)
                fprintf(stderr, "  -> median %.1f kH/s, %.1f ms per launch%s\n", median(f) / 1e3,
                        threads * f.pt / median(f) * 1e3, i == win ? "  (chosen)" : "");
            else
                fprintf(stderr, "%s\n", i == win ? "  (chosen)" : "");
        }
    }
    g.tpb = fin[win].tpb;
    g.blocks = fin[win].blocks;
    g.per_thread = fin[win].pt;

    // 3. The check with real launches: while one takes too long, cut per_thread (then the grid) to fit.
    for (int i = 0; i < 8; i++) {
        double s = timed(g.tpb, g.blocks, g.per_thread, 3);
        if (log)
            fprintf(stderr, "powm tune GPU %d: check %dx%dx%u  %.1f ms\n", dev, g.blocks, g.tpb, g.per_thread,
                    s * 1e3);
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

// The sustained rate of one setting (H/s): two launches to settle, then the median of three, each timed
// by the host clock. run() makes one launch of `hashes_per_launch` and returns false on an error; then
// the result is negative.
template <class Run>
double pmh_tune_rate(double hashes_per_launch, Run run) {
    using clk = std::chrono::steady_clock;
    bool ok = run() && run();
    double v[3] = {0, 0, 0};
    for (int i = 0; ok && i < 3; i++) {
        clk::time_point t0 = clk::now();
        ok = run();
        double s = std::chrono::duration<double>(clk::now() - t0).count();
        v[i] = s > 0 ? hashes_per_launch / s : 0;
    }
    if (!ok) return -1;
    std::sort(v, v + 3);
    return v[1];
}

// The share of full DAG reads, full8 of every 8 (the rest read the compact DAG and expand it,
// src/mh1_fast.cuh) — measured at the tuned grid with real launches, a few in a row, so that the card
// sits at its power limit. Short launches run at boost clocks and favour the compact path: on an RTX
// PRO 6000 at 450 W, 20 ms launches put compact-only first (2.4 MH/s), sustained it gave 1.9-2.0 MH/s and
// 4 of 8 full reads won (2.3 MH/s, full reads only 1.79). run(full8) makes one launch and returns false on
// an error. Returns the best full8, and its rate and the rate with full reads only through the pointers.
// `around` < 0 tries every share; otherwise only that one and its two neighbours — the second pass, after
// the grid was tuned again for the share that won: the best share moves with the grid (an RTX 4080 is best
// at 1 of 8 with 4 blocks per SM, and at 3 of 8 with 8).
template <class Run>
uint32_t pmh_tune_full8(int dev, double hashes_per_launch, Run run, double *best_rate, double *full_rate,
                        int around = -1) {
    const bool log = pmh_tune_log_on();
    const uint32_t CAND[] = {8, 7, 6, 5, 4, 3, 2, 1, 0};
    uint32_t best = around < 0 ? 8u : (uint32_t)around;
    *best_rate = 0;
    *full_rate = 0;
    for (uint32_t f : CAND) {
        if (around >= 0 && (f + 1 < (uint32_t)around || f > (uint32_t)around + 1)) continue;
        double rate = pmh_tune_rate(hashes_per_launch, [&]() { return run(f); });
        if (rate < 0) {
            if (log) fprintf(stderr, "powm tune GPU %d: full8 %u failed\n", dev, f);
            continue;
        }
        if (log) fprintf(stderr, "powm tune GPU %d: full8 %u  %.1f kH/s\n", dev, f, rate / 1e3);
        if (f == 8) *full_rate = rate;
        // a mix must beat full reads only by 1 % to be worth the compact DAG
        if (rate > *best_rate * (around < 0 && best == 8 && f != 8 ? 1.01 : 1.0)) {
            *best_rate = rate;
            best = f;
        }
    }
    return best;
}

