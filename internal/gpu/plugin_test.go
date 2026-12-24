package gpu

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"powmachina/internal/mh"
)

// These tests run a real GPU plugin (CUDA or HIP) against internal/mh — the hardware gate of rule 3
// that a plugin must pass before anyone mines with it. They need a card, so they are opt-in:
//
//	POWM_GPU_TEST_LIB=/abs/path/libpowm-hip.so go test ./internal/gpu -run Plugin -v
//
// On a machine without Go the same tests run from a compiled test binary (go test -c), see
// machinahash-cuda/README.md. POWM_VECTORS points at vectors/mh-test-vectors.txt when the binary does
// not run from internal/gpu.

func testPlugin(t *testing.T) *Plugin {
	t.Helper()
	path := os.Getenv("POWM_GPU_TEST_LIB")
	if path == "" {
		t.Skip("POWM_GPU_TEST_LIB is not set (an absolute path to the GPU plugin)")
	}
	p, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Devices()) == 0 {
		t.Fatal("the plugin sees no GPU")
	}
	return p
}

type laneGVector struct {
	header [80]byte
	nonce  uint64
	want   [32]byte
}

func loadLaneGVectors(t *testing.T) []laneGVector {
	t.Helper()
	path := os.Getenv("POWM_VECTORS")
	if path == "" {
		path = "../../vectors/mh-test-vectors.txt"
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("test vectors: %v (set POWM_VECTORS)", err)
	}
	defer f.Close()
	var out []laneGVector
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) != 4 || fs[0] != "G" {
			continue
		}
		var v laneGVector
		h, err1 := hex.DecodeString(fs[1])
		w, err2 := hex.DecodeString(fs[3])
		n, err3 := strconv.ParseUint(fs[2], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || len(h) != 80 || len(w) != 32 {
			t.Fatalf("a bad vector line: %q", sc.Text())
		}
		copy(v.header[:], h)
		copy(v.want[:], w)
		v.nonce = n
		out = append(out, v)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("%s has no lane G vectors", path)
	}
	return out
}

// The official vectors (TestDag(0), the same as tests/test_lanes.cu): every one through pmc_hash.
func TestPluginVectors(t *testing.T) {
	p := testPlugin(t)
	vecs := loadLaneGVectors(t)
	params := mh.TestDag(0)
	cache := mh.BuildCache(params)
	ops := mh.NewRandMath(0).OpsRaw()
	for _, info := range p.Devices() {
		d, err := p.Open(info.Index)
		if err != nil {
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		if err := d.SetEpoch(cache.Words(), uint32(params.DatasetItems()), ops); err != nil {
			d.Close()
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		bad := 0
		for i, v := range vecs {
			got, err := d.Hash(&v.header, v.nonce)
			if err != nil {
				d.Close()
				t.Fatalf("GPU %d vector %d: %v", info.Index, i, err)
			}
			if got != v.want {
				if bad < 3 {
					t.Errorf("GPU %d vector %d: want %x, got %x", info.Index, i, v.want, got)
				}
				bad++
			}
		}
		d.Close()
		t.Logf("GPU %d %s: lane G %d/%d vectors bit-exact", info.Index, info.Name, len(vecs)-bad, len(vecs))
		if bad > 0 {
			t.Errorf("GPU %d: %d of %d vectors differ — do not mine with this plugin", info.Index, bad, len(vecs))
		}
	}
}

// pmc_search: every nonce it reports has to meet the target by internal/mh and lie in the range the
// launch covered, including a range that wraps past 2^64.
func TestPluginSearch(t *testing.T) {
	p := testPlugin(t)
	params := mh.TestDag(0)
	cache := mh.BuildCache(params)
	math := mh.NewRandMath(0)
	dag := mh.BuildFullDagFrom(cache)
	h := mh.NewHasher()
	defer h.Close()
	var header [80]byte
	for i := range header {
		header[i] = byte(i*29 + 7)
	}
	// ~1 hash in 8192 meets it: a few to tens of hits per launch, under the 64 the plugin keeps.
	var target [32]byte
	for i := range target {
		target[i] = 0xff
	}
	target[0], target[1] = 0x00, 0x07
	for _, info := range p.Devices() {
		d, err := p.Open(info.Index)
		if err != nil {
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		if err := d.SetEpoch(cache.Words(), uint32(params.DatasetItems()), math.OpsRaw()); err != nil {
			d.Close()
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		if err := d.SetJob(&header, &target); err != nil {
			d.Close()
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		total := 0
		for _, start := range []uint64{0, 1 << 40, ^uint64(0) - 5000} {
			nonces, hashes, err := d.Search(start)
			if err != nil {
				d.Close()
				t.Fatalf("GPU %d: %v", info.Index, err)
			}
			if hashes == 0 {
				t.Errorf("GPU %d: a launch with no hashes", info.Index)
			}
			for _, n := range nonces {
				if n-start >= hashes { // unsigned: also catches a nonce below start
					t.Errorf("GPU %d: nonce %d outside [%d, +%d)", info.Index, n, start, hashes)
				}
				want, err := h.HashWithDag(dag, math, &header, n, mh.LaneG)
				if err != nil {
					t.Fatal(err)
				}
				if !mh.MeetsTarget(&want, &target) {
					t.Errorf("GPU %d: nonce %d does not meet the target by internal/mh (%x)", info.Index, n, want)
				}
			}
			total += len(nonces)
		}
		tpb, blocks, pt := d.Config()
		d.Close()
		t.Logf("GPU %d %s: %d hits checked, grid %d x %d x %d", info.Index, info.Name, total, blocks, tpb, pt)
		if total == 0 {
			t.Errorf("GPU %d: no hit in three launches at ~1/8192 — the search finds nothing", info.Index)
		}
	}
}

// A real epoch (the mainnet profile, a ~1 GiB DAG built on the card) checked the way the miner checks
// it, through the light verifier — a large DAG exercises addressing that the 8 MiB vectors do not.
func TestPluginMainnetEpoch(t *testing.T) {
	p := testPlugin(t)
	if testing.Short() {
		t.Skip("-short")
	}
	const epoch = 1
	params := mh.MainnetDag(epoch)
	cache := mh.BuildCache(params)
	verify := mh.NewLightVerifierFrom(epoch, cache)
	ops := mh.NewRandMath(epoch).OpsRaw()
	h := mh.NewHasher()
	defer h.Close()
	for _, info := range p.Devices() {
		if info.Memory < uint64(params.DatasetBytes)+(256<<20) {
			t.Logf("GPU %d: %d MB is too little for the %d MB DAG, skipped", info.Index, info.Memory>>20, params.DatasetBytes>>20)
			continue
		}
		d, err := p.Open(info.Index)
		if err != nil {
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		if err := d.SetEpoch(cache.Words(), uint32(params.DatasetItems()), ops); err != nil {
			d.Close()
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		var header [80]byte
		for i := range header {
			header[i] = byte(i*131 + 3)
		}
		for i := uint64(0); i < 8; i++ {
			nonce := i*0x9e3779b97f4a7c15 + 11
			got, err := d.Hash(&header, nonce)
			if err != nil {
				d.Close()
				t.Fatalf("GPU %d: %v", info.Index, err)
			}
			want, err := h.Hash(verify, &header, nonce, mh.LaneG)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got[:], want[:]) {
				t.Errorf("GPU %d epoch %d nonce %d: want %x, got %x", info.Index, epoch, nonce, want, got)
			}
		}
		d.Close()
		t.Logf("GPU %d %s: epoch %d (%d MB DAG) — 8 hashes match the light verifier", info.Index, info.Name, epoch, params.DatasetBytes>>20)
	}
}

// The sustained speed of the plugin on the mainnet profile, the way the miner drives it: launch after
// launch for POWM_GPU_SUSTAIN seconds against a target nothing meets, the second half counted. The
// tuning measures every setting for about a second; a card at its power limit takes longer than that
// to settle, so this is the number to compare builds by. Skipped unless the variable is set.
func TestPluginSustained(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("POWM_GPU_SUSTAIN"))
	if secs <= 0 {
		t.Skip("POWM_GPU_SUSTAIN is not set")
	}
	p := testPlugin(t)
	const epoch = 0
	params := mh.MainnetDag(epoch)
	cache := mh.BuildCache(params)
	ops := mh.NewRandMath(epoch).OpsRaw()
	for _, info := range p.Devices() {
		if info.Memory < uint64(params.DatasetBytes)+(256<<20) {
			t.Logf("GPU %d: %d MB is too little for the %d MB DAG, skipped", info.Index, info.Memory>>20, params.DatasetBytes>>20)
			continue
		}
		d, err := p.Open(info.Index)
		if err != nil {
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		if err := d.SetEpoch(cache.Words(), uint32(params.DatasetItems()), ops); err != nil {
			d.Close()
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		var header [80]byte
		var target [32]byte // all zero: nothing meets it
		if err := d.SetJob(&header, &target); err != nil {
			d.Close()
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		total := time.Duration(secs) * time.Second
		begin := time.Now()
		var nonce, counted uint64
		var from time.Time
		for time.Since(begin) < total {
			_, hashes, err := d.Search(nonce)
			if err != nil {
				d.Close()
				t.Fatalf("GPU %d: %v", info.Index, err)
			}
			nonce += hashes
			if time.Since(begin) >= total/2 {
				if from.IsZero() {
					from = time.Now()
				} else {
					counted += hashes
				}
			}
		}
		rate := float64(counted) / time.Since(from).Seconds()
		tpb, blocks, pt := d.Config()
		d.Close()
		t.Logf("GPU %d %s: %.0f kH/s sustained over the last %d s, grid %d x %d x %d", info.Index, info.Name, rate/1e3, secs/2, blocks, tpb, pt)
	}
}

// Many RANDMATH sequences, not one: the vectors are all epoch 0 and the mainnet test is epoch 1, and
// those two together never use one of the nine operations. The CUDA plugin also compiles a kernel
// per epoch with the sequence baked in, so every epoch is a different program. Each epoch here goes
// through pmc_hash and pmc_search and is checked against internal/mh on the 8 MiB test DAG.
func TestPluginEpochs(t *testing.T) {
	p := testPlugin(t)
	if testing.Short() {
		t.Skip("-short")
	}
	const epochs = 12 // the first epoch count that uses all nine operations
	kinds := map[uint8]bool{}
	for e := uint64(0); e < epochs; e++ {
		for _, op := range mh.NewRandMath(e).OpsRaw() {
			kinds[op[0]] = true
		}
	}
	if len(kinds) != 9 {
		t.Fatalf("epochs 0..%d use %d of the 9 operations — raise the count", epochs-1, len(kinds))
	}
	params := mh.TestDag(0)
	cache := mh.BuildCache(params)
	dag := mh.BuildFullDagFrom(cache)
	h := mh.NewHasher()
	defer h.Close()
	var header [80]byte
	for i := range header {
		header[i] = byte(i*53 + 17)
	}
	var target [32]byte // ~1 hash in 8192
	for i := range target {
		target[i] = 0xff
	}
	target[0], target[1] = 0x00, 0x07
	for _, info := range p.Devices() {
		d, err := p.Open(info.Index)
		if err != nil {
			t.Fatalf("GPU %d: %v", info.Index, err)
		}
		hits := 0
		for e := uint64(0); e < epochs; e++ {
			math := mh.NewRandMath(e)
			if err := d.SetEpoch(cache.Words(), uint32(params.DatasetItems()), math.OpsRaw()); err != nil {
				d.Close()
				t.Fatalf("GPU %d epoch %d: %v", info.Index, e, err)
			}
			for i := uint64(0); i < 4; i++ {
				nonce := e*1_000_003 + i*0x9e3779b97f4a7c15
				got, err := d.Hash(&header, nonce)
				if err != nil {
					d.Close()
					t.Fatalf("GPU %d epoch %d: %v", info.Index, e, err)
				}
				want, err := h.HashWithDag(dag, math, &header, nonce, mh.LaneG)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("GPU %d epoch %d nonce %d: want %x, got %x", info.Index, e, nonce, want, got)
				}
			}
			if err := d.SetJob(&header, &target); err != nil {
				d.Close()
				t.Fatalf("GPU %d: %v", info.Index, err)
			}
			start := e << 32
			nonces, hashes, err := d.Search(start)
			if err != nil {
				d.Close()
				t.Fatalf("GPU %d epoch %d: %v", info.Index, e, err)
			}
			if len(nonces) == 0 {
				t.Errorf("GPU %d epoch %d: no hit in %d hashes at ~1/8192", info.Index, e, hashes)
			}
			for _, n := range nonces {
				if n-start >= hashes {
					t.Errorf("GPU %d epoch %d: nonce %d outside [%d, +%d)", info.Index, e, n, start, hashes)
				}
				want, err := h.HashWithDag(dag, math, &header, n, mh.LaneG)
				if err != nil {
					t.Fatal(err)
				}
				if !mh.MeetsTarget(&want, &target) {
					t.Errorf("GPU %d epoch %d: nonce %d does not meet the target by internal/mh", info.Index, e, n)
				}
			}
			hits += len(nonces)
		}
		d.Close()
		t.Logf("GPU %d %s: %d epochs, 4 hashes each + %d search hits match internal/mh", info.Index, info.Name, epochs, hits)
	}
}

// Load("") picks the plugin next to the binary that sees a card: run the compiled test binary from a
// directory with the plugins in it (go test -c), POWM_GPU_TEST_AUTO=<the file name it should pick>.
func TestPluginAutoLoad(t *testing.T) {
	want := os.Getenv("POWM_GPU_TEST_AUTO")
	if want == "" {
		t.Skip("POWM_GPU_TEST_AUTO is not set (the plugin file name Load should pick)")
	}
	p, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Base(p.Path); got != want {
		t.Fatalf("Load picked %s (%d devices), want %s", got, len(p.Devices()), want)
	}
	for _, d := range p.Devices() {
		t.Logf("%s: GPU %d: %s", filepath.Base(p.Path), d.Index, p.Describe(d))
	}
}
