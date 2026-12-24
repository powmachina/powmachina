// The packed per-epoch kernels (plugin/epoch_pack.h, written by tools/pack.cpp) — the decoder. Host code.
//
// A blob is a sequence of [literal run][match]: varint n, n literal bytes, then — unless the input ends
// there — varint (length - PMZ_MIN_MATCH) and varint distance back into the output. Varints are
// little-endian base 128. No entropy coding: PTX is text with long repeats, and this takes it to about a
// quarter with a decoder short enough to read. pmz_unpack checks every bound and returns false on a blob
// that does not decode to exactly `raw` bytes — the plugin then mines with the generic kernel.
#pragma once
#include <cstddef>
#include <cstdint>

#define PMZ_MIN_MATCH 4

static inline bool pmz_varint(const unsigned char *&p, const unsigned char *end, size_t &v) {
    v = 0;
    for (int shift = 0; shift < 35; shift += 7) {
        if (p >= end) return false;
        unsigned char c = *p++;
        v |= (size_t)(c & 0x7f) << shift;
        if (!(c & 0x80)) return true;
    }
    return false;
}

static inline bool pmz_unpack(const unsigned char *in, size_t in_len, unsigned char *out, size_t raw) {
    const unsigned char *p = in, *end = in + in_len;
    size_t o = 0;
    while (p < end) {
        size_t n;
        if (!pmz_varint(p, end, n) || n > (size_t)(end - p) || n > raw - o) return false;
        for (size_t i = 0; i < n; i++) out[o + i] = p[i];
        p += n;
        o += n;
        if (p == end) break;
        size_t len, dist;
        if (!pmz_varint(p, end, len) || !pmz_varint(p, end, dist)) return false;
        len += PMZ_MIN_MATCH;
        if (dist == 0 || dist > o || len > raw - o) return false;
        for (size_t i = 0; i < len; i++) out[o + i] = out[o + i - dist];  // may overlap: byte by byte
        o += len;
    }
    return o == raw;
}
