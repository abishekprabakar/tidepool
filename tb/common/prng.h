// Seeded pseudo-random number generator shared by the testbenches.
//
// Why not <random>: the C++ standard fixes the output of the engines but not
// of the distribution classes, so the same seed can give different stimulus on
// different standard libraries. A test named by (test, seed) must mean the same
// program everywhere, otherwise a cached result could describe a different test.
#ifndef TIDEPOOL_TB_PRNG_H
#define TIDEPOOL_TB_PRNG_H

#include <cstdint>

struct Prng {
    uint64_t state;
};

// splitmix64: one addition and three xor-shift-multiply steps per value.
inline uint64_t prng_next(Prng &p) {
    p.state += 0x9E3779B97F4A7C15ULL;
    uint64_t z = p.state;
    z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9ULL;
    z = (z ^ (z >> 27)) * 0x94D049BB133111EBULL;
    return z ^ (z >> 31);
}

inline uint32_t prng_u32(Prng &p) {
    return (uint32_t)(prng_next(p) >> 32);
}

// Returns a value in [0, n). n must be greater than zero. The modulo gives a
// very slight bias towards small values, which does not matter for stimulus.
inline uint32_t prng_below(Prng &p, uint32_t n) {
    return (uint32_t)(prng_next(p) % n);
}

// FNV-1a hash of a string. Used to mix a label into the seed.
inline uint64_t hash_label(const char *label) {
    uint64_t h = 0xCBF29CE484222325ULL;
    for (const char *c = label; *c != '\0'; c++) {
        h ^= (uint8_t)*c;
        h *= 0x100000001B3ULL;
    }
    return h;
}

// Makes a generator for one purpose. The label keeps streams apart: two tests
// run with the same seed get different programs, and the stream that places an
// injected fault never disturbs the stream that generates the stimulus.
inline Prng prng_make(const char *label, uint64_t seed) {
    Prng p;
    p.state = seed ^ hash_label(label);
    prng_next(p);
    return p;
}

#endif
