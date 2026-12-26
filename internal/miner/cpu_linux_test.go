//go:build linux

package miner

import (
	"errors"
	"runtime"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// Started on fewer CPUs than it has threads (taskset, a container's cpuset), the miner pins every
// thread to a CPU it was given — round again over them — and never to one outside.
func TestThreadsStayInsideASmallerMask(t *testing.T) {
	var mask unix.CPUSet
	for _, cpu := range []int{12, 13, 14, 15} {
		mask.Set(cpu)
	}
	cpus := maskCPUs(&mask, nil)
	if !slices.Equal(cpus, []int{12, 13, 14, 15}) {
		t.Fatalf("the CPUs of the mask 12-15 are %v", cpus)
	}
	// The order goes by the machine's cores, which the test does not choose; it is the same CPUs.
	order := coreOrder(cpus)
	if sorted := slices.Sorted(slices.Values(order)); !slices.Equal(sorted, cpus) {
		t.Fatalf("the order %v is not the CPUs of the mask %v", order, cpus)
	}
	const threads = 10
	on := map[int]int{}
	for i := range threads {
		cpu := threadCPU(order, i)
		if !mask.IsSet(cpu) {
			t.Fatalf("thread %d is pinned to CPU %d, outside the mask %v", i, cpu, cpus)
		}
		on[cpu]++
	}
	for _, cpu := range cpus {
		if on[cpu] < threads/len(cpus) || on[cpu] > threads/len(cpus)+1 {
			t.Fatalf("CPU %d has %d of %d threads on %d CPUs: %v", cpu, on[cpu], threads, len(cpus), on)
		}
	}

	// A mask that cannot be read, or an empty one, leaves the count of CPUs to go by.
	var none unix.CPUSet
	for _, got := range [][]int{maskCPUs(&mask, errors.New("no affinity here")), maskCPUs(&none, nil)} {
		if len(got) != runtime.NumCPU() || got[0] != 0 || got[len(got)-1] != runtime.NumCPU()-1 {
			t.Fatalf("without a mask the CPUs are %v, want 0…%d", got, runtime.NumCPU()-1)
		}
	}
	if cpu := threadCPU(nil, 3); cpu != -1 {
		t.Fatalf("with no CPUs to pin to thread 3 got CPU %d", cpu)
	}
}
