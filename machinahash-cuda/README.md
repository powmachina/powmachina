# machinahash-cuda

The CUDA kernel of **MachinaHash-G** (lane G). **The reference is `internal/mh`** — the kernel has to
be bit-exact, otherwise the GPU mines blocks the network rejects.

**Lane C is not here and will not be.** It is RandomX v2, that is CPU territory — the gate
decides that by measurement (the algorithm spec, §7.5).

## The build

The GPU machines deliberately do not have `nvcc`; compilation happens in a container, so that their
configuration does not change:

```sh
./build.sh tests/test_dag.cu test_dag              # sm_86 + sm_120
ARCH="-gencode arch=compute_86,code=sm_86" ./build.sh ...   # Ampere only
```

## The tests

The fixtures are generated from the reference and do not belong in the repo (`.gitignore`) — from the
repo's root:

```sh
go run ./cmd/mh-refvals > machinahash-cuda/tests/refvals.txt
go run ./cmd/mh-dumpdag <dir>              # the test profile: the cache + the whole dataset
MH_MAINNET=1 go run ./cmd/mh-dumpdag <dir> # mainnet: the cache + spot checks
```

| test | what it verifies |
|---|---|
| `test_primitives` | BLAKE3 (16 lengths × 3 XOF lengths) against the reference — lane G's only primitive |
| `test_dag` | the whole 8 MiB dataset of the test profile, item by item |
| `test_dag_big` | a 1 GiB dataset at the mainnet size + 64 spot checks |
| `test_lanes` | 500 lane G vectors (the lane C rows are skipped — that is RandomX) |
| `bench_laneg` | the lane G hashrate on the mainnet profile (gate 2) |

## The miner's plugin

`plugin/powm_cuda.cu` → `bin/libpowm-cuda.so` (`plugin/build.sh`; in a container by default,
`NO_DOCKER=1 plugin/build.sh` uses a local CUDA 13 nvcc with the same flags) — the miner loads it through
dlopen. The search kernel is `src/mh1_fast.cuh`: a warp loads the DAG items together (16 threads ×
16 B = one coalesced 256 B read), and the BLAKE3 inputs are assembled word by word in registers.
`test_lanes` with `-DMH_FAST` verifies 500/500 vectors on this path too.

| | mh1 (byte buffers) | mh1_fast |
|---|---|---|
| RTX 3090 | 380 kH/s (43 %) | **847 kH/s (95 % of the ceiling)** |
| RTX PRO 6000 | 1.08 MH/s | **1.79 MH/s** |

### The compact DAG and the per-epoch kernel (v1.0.6)

The plugin's default kernel (sm_75 and newer) is `src/search_reg.cuh`:

- **A compact DAG.** The last step of a DAG item is a BLAKE3 hash whose state fits into 64 bytes
  (`mh_item_compact`, `src/dag.cuh`), so the plugin keeps a second dataset of 64 B per item and
  rebuilds the 256 B item on the card. How many of the 8 reads stay full is measured at start.
- **One kernel per epoch.** The RANDMATH program is compiled in as constants and the mix stays in
  registers. `plugin/build.sh` compiles the epochs of `plugin/epoch_ops.h` to PTX and packs them into
  the plugin. Past the last one the generic kernel (`src/mh1_fast.cuh`) mines and the plugin says so.
  Move the range with every release: `go test ./internal/gpu -run TestEpochOps -update`.
- **Memory warps.** A few of every 16 warps may read only full items while the others compute; the
  number is measured at start too.

| | v1.0.5 | v1.0.6 |
|---|---|---|
| RTX PRO 6000 (450 W) | 1.79 MH/s | **2.72 MH/s** |
| RTX 4080 (Windows) | 0.70 MH/s | **1.39 MH/s** |

Both with the miner, all shares accepted. The Pascal plugin and the AMD plugin do not have this kernel.

`POWM_GPU_FULL8=0..8`, `POWM_GPU_ROWS=16|8`, `POWM_GPU_MEM=0..8` and `POWM_GPU_KERNEL=generic` fix what
is otherwise measured; `POWM_GPU_TUNE_LOG=1` prints the tuning.

## AMD (HIP, 2026-12-07)

The same kernels run on AMD RDNA cards (wave32: RX 5000–9000 and the RDNA APUs). There is no AMD
copy of the algorithm: `hip/kernels.hip` only includes `src/`, and the few spellings that differ
between nvcc and hipcc are in `src/compat.cuh`. The search kernels (`src/search.cuh`) are shared by
both plugins.

`hip/build.sh` → `bin/libpowm-hip.so` and `bin/powm-hip.dll`, all in containers (ROCm pinned):
hipcc compiles one code object for every RDNA target, the host (`hip/powm_hip.cpp`) is plain C++
that loads the AMD runtime at run time (`amdhip64_6/7.dll` from the driver, `libamdhip64` from ROCm)
and puts the code object on the card. The interface is the CUDA plugin's (`plugin/powm_cuda.h`); the
miner tries `powm-cuda` first, then `powm-hip`.

Verify on a card before mining with it — the same test works for both plugins:

```
POWM_GPU_TEST_LIB=/abs/path/libpowm-hip.so go test ./internal/gpu -run Plugin -v
```

It checks the 500 vectors through `pmc_hash`, every nonce `pmc_search` reports against
`internal/mh`, and a real ~1 GiB epoch against the light verifier. On Windows the same tests run
from a cross-compiled `go test -c` binary. First result: RX 6800 (gfx1030), 500/500, 528 kH/s with
the official miner (2026-12-07).

## Measured

**500 of 500 lane G vectors match bit-exact on both cards** (sm_86 and sm_120).

### The hashrate, the mainnet profile (a 1 GiB DAG)

| | RTX PRO 6000 (a ceiling of 1,792 GB/s) | RTX 3090 (a ceiling of 936 GB/s) |
|---|---|---|
| **lane G** | **1,115,844 H/s · 1,170 GB/s · 65 % of the ceiling** | **390,867 H/s · 410 GB/s · 44 % of the ceiling** |

The CPU side (an EPYC 9474F, 96 threads): lane G 64,515 H/s. **Gate 2 = 17.3×** for the 6000, 6.1×
for the 3090 against the hardest CPU reference there is.

### Generating the DAG

| | RTX PRO 6000 | RTX 3090 |
|---|---|---|
| an 8 MiB dataset (the test one) | 0.6 ms · 12.7 GiB/s | 2.1 ms · 3.8 GiB/s |
| a 1 GiB dataset (mainnet) | **31 ms · 32.3 GiB/s** | **376 ms · 2.7 GiB/s** |

An epoch lasts ≈ 6.9 days, so the rebuild is negligible even on Ampere.

## Why the kernel looks the way it does

Two choices carry most of the hashrate:

**`mix` lives in shared memory, with a stride of 65** (bank padding). In global memory it would
cost 2.5 MiB of pointless traffic per hash against 1 MiB of useful DAG — 72 % of the bandwidth
wasted.

**A DAG item is read as 16× `uint4` through `__ldg`**, and a thread keeps no scratchpad: it needs
65 words of shared memory and VRAM holds the DAG alone, so nothing but the memory bus caps the
number of concurrent hashes.

**Measured and of no effect:** Lemire's fastmod instead of `% items` — the kernel is memory bound,
not ALU bound. It is kept; it helps on weaker cards.

## Notes on the port

- **BLAKE3 is trimmed to one chunk.** Every input in MH-1 is under 1 KiB (the longest is 290 B), so
  tree nodes are not needed. `b3_xof` has an assert for it — a longer input crashes the kernel
  instead of it silently returning a hash outside consensus.
- **The domain lengths are checked by `static_assert`** in `params.cuh`. A typo in a domain = a
  different hash = a fork.
