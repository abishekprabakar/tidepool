// Reference SHA-256. See sha256_ref.h.
#include "sha256_ref.h"

// Round constants: the first 32 bits of the fractional parts of the cube roots
// of the first 64 prime numbers (FIPS 180-4, section 4.2.2).
static const uint32_t K[64] = {
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2};

// Initial hash value: the first 32 bits of the fractional parts of the square
// roots of the first eight prime numbers (section 5.3.3).
static const uint32_t H_INIT[8] = {0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
                                   0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19};

static uint32_t rotate_right(uint32_t value, uint32_t amount) {
    return (value >> amount) | (value << (32 - amount));
}

// Processes one 64-byte block and updates the eight-word state (section 6.2.2).
static void compress(uint32_t state[8], const uint8_t *block) {
    // Message schedule: the first 16 words are the block itself, read as
    // big-endian words; the other 48 are derived from earlier ones.
    uint32_t w[64];
    for (int i = 0; i < 16; i++) {
        w[i] = ((uint32_t)block[4 * i] << 24) | ((uint32_t)block[4 * i + 1] << 16) |
               ((uint32_t)block[4 * i + 2] << 8) | (uint32_t)block[4 * i + 3];
    }
    for (int i = 16; i < 64; i++) {
        uint32_t s0 = rotate_right(w[i - 15], 7) ^ rotate_right(w[i - 15], 18) ^ (w[i - 15] >> 3);
        uint32_t s1 = rotate_right(w[i - 2], 17) ^ rotate_right(w[i - 2], 19) ^ (w[i - 2] >> 10);
        w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }

    uint32_t a = state[0];
    uint32_t b = state[1];
    uint32_t c = state[2];
    uint32_t d = state[3];
    uint32_t e = state[4];
    uint32_t f = state[5];
    uint32_t g = state[6];
    uint32_t h = state[7];

    for (int i = 0; i < 64; i++) {
        uint32_t big_sigma1 = rotate_right(e, 6) ^ rotate_right(e, 11) ^ rotate_right(e, 25);
        uint32_t choose = (e & f) ^ (~e & g);
        uint32_t temp1 = h + big_sigma1 + choose + K[i] + w[i];
        uint32_t big_sigma0 = rotate_right(a, 2) ^ rotate_right(a, 13) ^ rotate_right(a, 22);
        uint32_t majority = (a & b) ^ (a & c) ^ (b & c);
        uint32_t temp2 = big_sigma0 + majority;

        h = g;
        g = f;
        f = e;
        e = d + temp1;
        d = c;
        c = b;
        b = a;
        a = temp1 + temp2;
    }

    state[0] += a;
    state[1] += b;
    state[2] += c;
    state[3] += d;
    state[4] += e;
    state[5] += f;
    state[6] += g;
    state[7] += h;
}

void sha256_pad(const std::vector<uint8_t> &message, std::vector<uint8_t> &padded) {
    padded = message;
    padded.push_back(0x80);
    // Leave exactly eight bytes at the end of the last block for the length.
    while (padded.size() % 64 != 56) {
        padded.push_back(0x00);
    }
    uint64_t length_bits = (uint64_t)message.size() * 8;
    for (int shift = 56; shift >= 0; shift -= 8) {
        padded.push_back((uint8_t)(length_bits >> shift));
    }
}

void sha256_digest(const std::vector<uint8_t> &message, uint32_t digest[8]) {
    std::vector<uint8_t> padded;
    sha256_pad(message, padded);

    for (int i = 0; i < 8; i++) {
        digest[i] = H_INIT[i];
    }
    for (size_t offset = 0; offset < padded.size(); offset += 64) {
        compress(digest, &padded[offset]);
    }
}

bool sha256_self_check() {
    // FIPS 180-4 example: SHA-256("abc").
    static const uint32_t expected[8] = {0xba7816bf, 0x8f01cfea, 0x414140de, 0x5dae2223,
                                         0xb00361a3, 0x96177a9c, 0xb410ff61, 0xf20015ad};
    std::vector<uint8_t> message;
    message.push_back('a');
    message.push_back('b');
    message.push_back('c');

    uint32_t digest[8];
    sha256_digest(message, digest);
    for (int i = 0; i < 8; i++) {
        if (digest[i] != expected[i]) {
            return false;
        }
    }
    return true;
}
