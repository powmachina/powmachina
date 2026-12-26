//go:build linux

package miner

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// L3Bytes is the sum of the L3 caches of every instance (sysfs). 0 = unknown.
//
// The instances are told apart by `id` (if that is missing, by the list of sharing CPUs). Virtual
// machines report the topology inconsistently (for instance 16 instances with different ids, each
// "shared" by every CPU) — better to overestimate the L3 and leave more threads than to slow the miner
// down by half.
func L3Bytes() uint64 {
	seen := map[string]bool{}
	var total uint64
	dirs, _ := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*/cache/index3")
	for _, d := range dirs {
		key, err := os.ReadFile(filepath.Join(d, "id"))
		if err != nil {
			key, err = os.ReadFile(filepath.Join(d, "shared_cpu_list"))
		}
		if err != nil || seen[string(key)] {
			continue
		}
		seen[string(key)] = true
		size, err := os.ReadFile(filepath.Join(d, "size"))
		if err != nil {
			continue
		}
		total += parseSize(strings.TrimSpace(string(size)))
	}
	return total
}

func parseSize(s string) uint64 {
	mul := uint64(1)
	switch {
	case strings.HasSuffix(s, "K"):
		mul, s = 1<<10, strings.TrimSuffix(s, "K")
	case strings.HasSuffix(s, "M"):
		mul, s = 1<<20, strings.TrimSuffix(s, "M")
	}
	v, _ := strconv.ParseUint(s, 10, 64)
	return v * mul
}

// CoreOrder returns the CPUs in this order: first one logical CPU from every physical core, then the SMT
// siblings. The miner's threads are pinned in this order — with fewer threads than logical CPUs each one
// therefore gets a whole core.
func CoreOrder() []int { return coreOrder(allowedCPUs()) }

// coreOrder puts the given CPUs into the order of CoreOrder.
func coreOrder(cpus []int) []int {
	first, rest := []int{}, []int{}
	seen := map[string]bool{}
	for _, cpu := range cpus {
		sib, err := os.ReadFile("/sys/devices/system/cpu/cpu" + strconv.Itoa(cpu) + "/topology/thread_siblings_list")
		key := strings.TrimSpace(string(sib))
		if err != nil {
			key = strconv.Itoa(cpu)
		}
		if seen[key] {
			rest = append(rest, cpu)
			continue
		}
		seen[key] = true
		first = append(first, cpu)
	}
	sort.Ints(first)
	sort.Ints(rest)
	return append(first, rest...)
}

// startMask is the set of CPUs the process was started on (taskset, a container's cpuset), read
// before any thread of ours narrows its own.
var startMask, startMaskErr = func() (unix.CPUSet, error) {
	var set unix.CPUSet
	err := unix.SchedGetaffinity(0, &set)
	return set, err
}()

// allowedCPUs are the CPUs the miner may pin to. this used to
// be 0…NumCPU-1 — but NumCPU is how MANY CPUs the process may use, not WHICH. Started under
// `taskset -c 12-15` the miner pinned its four threads to CPUs 0–3, outside what it was given.
func allowedCPUs() []int { return maskCPUs(&startMask, startMaskErr) }

// maskCPUs lists the CPUs of an affinity mask. A mask that could not be read (err), or an empty
// one, gives 0…NumCPU-1.
func maskCPUs(mask *unix.CPUSet, err error) []int {
	var out []int
	if err == nil {
		for cpu := 0; cpu < 8*len(mask)*8 && len(out) < mask.Count(); cpu++ {
			if mask.IsSet(cpu) {
				out = append(out, cpu)
			}
		}
	}
	if len(out) == 0 {
		for cpu := range runtime.NumCPU() {
			out = append(out, cpu)
		}
	}
	return out
}

// pin pins the current goroutine to an OS thread and that thread to one CPU.
func pin(cpu int) {
	runtime.LockOSThread()
	var set unix.CPUSet
	set.Set(cpu)
	_ = unix.SchedSetaffinity(0, &set)
}
