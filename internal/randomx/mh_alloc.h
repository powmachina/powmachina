/* Transparent huge pages when hugetlb pages are not reserved.
 *
 * RandomX's ordinary allocator (AlignedAllocator → rx_aligned_alloc → _mm_malloc) asks for 64-byte
 * alignment, so a 2 MiB scratchpad never covers a whole 2 MiB page and the kernel cannot back it
 * with a transparent huge page; and it never says MADV_HUGEPAGE, so on a system with
 * transparent_hugepage/enabled = madvise (the default of several distributions) the 2 GiB dataset
 * stays in 4 KiB pages too.
 *
 * This header is included by the shim (rx_all_amd64.cpp) BEFORE the vendored sources, which stay
 * byte-identical: it only redirects _mm_malloc. Blocks of 2 MiB and more are aligned to 2 MiB and
 * advised. The memory's contents and every computed value are untouched — this is where the bytes
 * live, not what they are. _mm_free stays free(), which is what posix_memalign needs.
 *
 * POWM_RX_THP=0 turns it off (for measuring the difference).
 */
#ifndef MH_ALLOC_H
#define MH_ALLOC_H
#if defined(__linux__) && (defined(__x86_64__) || defined(__i386__))

#include <mm_malloc.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>

static inline void* mh_aligned_alloc(size_t n, size_t align) {
	const size_t huge = (size_t)2 << 20;
	void* p = NULL;
	const char* off = getenv("POWM_RX_THP");
	if (n >= huge && !(off && off[0] == '0')) {
		if (posix_memalign(&p, huge, n) != 0)
			return NULL;
		/* A hint only: when it fails the block is an ordinary one. */
		(void)madvise(p, n & ~(huge - 1), MADV_HUGEPAGE);
		return p;
	}
	if (posix_memalign(&p, align, n) != 0)
		return NULL;
	return p;
}
#define _mm_malloc(n, a) mh_aligned_alloc((n), (a))

#endif
#endif /* MH_ALLOC_H */
