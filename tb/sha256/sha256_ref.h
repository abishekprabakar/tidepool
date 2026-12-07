// Reference SHA-256 (FIPS 180-4) for the accelerator testbench.
//
// A direct software implementation, written to follow the standard line by
// line rather than to be fast. The testbench uses it two ways: sha256_pad()
// produces the padded blocks that are fed to the DUT, and sha256_digest()
// produces the digest the DUT is expected to return.
#ifndef TIDEPOOL_TB_SHA256_REF_H
#define TIDEPOOL_TB_SHA256_REF_H

#include <cstdint>
#include <vector>

// Appends the SHA-256 padding to a message: a 0x80 byte, zeros, then the
// message length in bits as a 64-bit big-endian number. The result is a whole
// number of 64-byte blocks.
void sha256_pad(const std::vector<uint8_t> &message, std::vector<uint8_t> &padded);

// Computes the digest of a message as eight 32-bit words, H0 first.
void sha256_digest(const std::vector<uint8_t> &message, uint32_t digest[8]);

// Checks the implementation above against the "abc" test vector published in
// the standard. The testbench calls this before trusting the reference.
bool sha256_self_check();

#endif
