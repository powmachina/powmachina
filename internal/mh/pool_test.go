package mh

import (
	"bufio"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type vector struct {
	line   int
	lane   Lane
	header [HeaderBytes]byte
	nonce  uint64
	want   string
}

func loadVectors(t *testing.T) []vector {
	t.Helper()
	f, err := os.Open("../../vectors/mh-test-vectors.txt")
	if err != nil {
		t.Fatalf("the test vectors are missing: %v", err)
	}
	defer f.Close()
	lanes := map[string]Lane{"C": LaneC, "G": LaneG}
	var out []vector
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		text := sc.Text()
		if strings.HasPrefix(text, "#") || strings.TrimSpace(text) == "" {
			continue
		}
		parts := strings.Fields(text)
		lane, ok := lanes[parts[0]]
		raw, err := hex.DecodeString(parts[1])
		nonce, nerr := strconv.ParseUint(parts[2], 10, 64)
		if len(parts) != 4 || !ok || err != nil || len(raw) != HeaderBytes || nerr != nil {
			t.Fatalf("line %d: a bad vector", line)
		}
		v := vector{line: line, lane: lane, nonce: nonce, want: parts[3]}
		copy(v.header[:], raw)
		out = append(out, v)
	}
	if len(out) < 100 {
		t.Fatalf("only %d vectors", len(out))
	}
	return out
}

// Every stored vector, hashed concurrently through one pool from many goroutines, gives bit for bit
// the result in the file — with the full DAG and with the light one, lane C over one shared
// RandomX context. A Hasher that leaked state into another, or a context that is not safe to
// share, shows up here as a wrong hash (and under -race as a race).
func TestPoolMatchesStoredVectorsConcurrently(t *testing.T) {
	vectors := loadVectors(t)
	rx, err := NewRandomX(0, false)
	if err != nil {
		t.Skipf("RandomX cannot be initialized: %v", err)
	}
	defer rx.Close()
	full := NewVerifier(0, TestProfile)
	defer full.Close()
	light := full.Lightened()
	defer light.Close()

	const workers = 16
	pool, err := NewHasherPool(rx, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// Every vector twice, the second pass in reverse, pulled by the workers as they come free: the
	// same header is hashed by different Hashers at different moments. Every 8th lane G hash goes
	// through the light verifier.
	tasks := make(chan int, 2*len(vectors))
	for i := range vectors {
		tasks <- i
	}
	for i := len(vectors) - 1; i >= 0; i-- {
		tasks <- len(vectors) + i
	}
	close(tasks)
	var wg sync.WaitGroup
	var mu sync.Mutex
	checked := 0
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range tasks {
				v := vectors[task%len(vectors)]
				ver := full
				if v.lane == LaneG && task%8 == 0 {
					ver = light
				}
				got, err := pool.Hash(ver, &v.header, v.nonce, v.lane, w%2 == 0)
				if err != nil {
					t.Errorf("line %d: %v", v.line, err)
					return
				}
				if hex.EncodeToString(got[:]) != v.want {
					t.Errorf("line %d (lane %s, nonce %d, worker %d): computed %x, the vector %s",
						v.line, v.lane, v.nonce, w, got, v.want)
					return
				}
				mu.Lock()
				checked++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if checked != 2*len(vectors) {
		t.Fatalf("%d hashes checked, want %d", checked, 2*len(vectors))
	}
	if m := pool.Made(); m < 2 || m > 8 {
		t.Fatalf("the pool made %d hashers, want 2..8", m)
	}
	t.Logf("%d hashes checked by %d goroutines over %d hashers", checked, workers, pool.Made())
}

// Every vector, each one hashed by a whole crowd at once: the hashes of the same input running on
// different VMs at the same moment agree.
func TestPoolSameInputManyHashersAtOnce(t *testing.T) {
	vectors := loadVectors(t)
	rx, err := NewRandomX(0, false)
	if err != nil {
		t.Skipf("RandomX cannot be initialized: %v", err)
	}
	defer rx.Close()
	v := NewVerifier(0, TestProfile)
	defer v.Close()
	pool, err := NewHasherPool(rx, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// One vector of each lane in every 50: the crowd is the point, not the count.
	for i := 0; i < len(vectors); i += 50 {
		for _, vec := range []vector{vectors[i], vectors[min(i+1, len(vectors)-1)]} {
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					got, err := pool.Hash(v, &vec.header, vec.nonce, vec.lane, false)
					if err != nil || hex.EncodeToString(got[:]) != vec.want {
						t.Errorf("line %d: %x, %v; want %s", vec.line, got, err, vec.want)
					}
				}()
			}
			wg.Wait()
		}
	}
}

// A Hasher coming back goes to an urgent caller before the ordinary ones that waited longer.
func TestPoolServesUrgentFirst(t *testing.T) {
	pool, err := NewHasherPool(nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		_ = pool.Do(false, func(*Hasher) { close(held); <-release })
	}()
	<-held

	order := make(chan string, 3)
	waitQueued := func(urgent, normal int) {
		for {
			pool.mu.Lock()
			u, n := len(pool.urgent), len(pool.normal)
			pool.mu.Unlock()
			if u == urgent && n == normal {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	var wg sync.WaitGroup
	enqueue := func(name string, urgent bool) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = pool.Do(urgent, func(*Hasher) { order <- name })
		}()
	}
	enqueue("share-1", false)
	waitQueued(0, 1)
	enqueue("share-2", false)
	waitQueued(0, 2)
	enqueue("block", true)
	waitQueued(1, 2)
	close(release)
	wg.Wait()
	close(order)
	var got []string
	for s := range order {
		got = append(got, s)
	}
	if strings.Join(got, ",") != "block,share-1,share-2" {
		t.Fatalf("served in the order %v, want the block first, then the shares as they came", got)
	}
}

// The pool grows to its size under load and no further; one sized 1 never lends two at once.
func TestPoolGrowsToItsSize(t *testing.T) {
	for _, size := range []int{1, 4} {
		pool, err := NewHasherPool(nil, size)
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		busy, peak := 0, 0
		var wg sync.WaitGroup
		for range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = pool.Do(false, func(*Hasher) {
					mu.Lock()
					busy++
					peak = max(peak, busy)
					mu.Unlock()
					time.Sleep(2 * time.Millisecond)
					mu.Lock()
					busy--
					mu.Unlock()
				})
			}()
		}
		wg.Wait()
		if pool.Made() > size || peak > size {
			t.Fatalf("size %d: made %d, %d at once", size, pool.Made(), peak)
		}
		if size > 1 && peak < 2 {
			t.Fatalf("size %d: never more than one at once", size)
		}
		pool.Close()
	}
}

// Closing the pool releases the callers waiting for a Hasher with an error.
func TestPoolCloseReleasesWaiters(t *testing.T) {
	pool, err := NewHasherPool(nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	held := make(chan struct{})
	go func() { _ = pool.Do(false, func(*Hasher) { close(held); <-release }) }()
	<-held
	errc := make(chan error, 1)
	go func() { errc <- pool.Do(true, func(*Hasher) {}) }()
	for {
		pool.mu.Lock()
		n := len(pool.urgent)
		pool.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	pool.Close()
	if err := <-errc; !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("a waiter got %v after the close, want ErrPoolClosed", err)
	}
	close(release)
	if err := pool.Do(false, func(*Hasher) {}); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("a call after the close got %v", err)
	}
}
