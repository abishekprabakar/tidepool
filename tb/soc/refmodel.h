// Reference model: a plain RV32I interpreter.
//
// It runs the same program as the DUT, one instruction at a time, with no
// notion of clock cycles. When the DUT halts, the testbench compares the DUT's
// registers and scratch memory against the state computed here. The model
// implements only what the generator emits: the 37 integer instructions,
// loads and stores inside the scratch window, and the store to SYSCTL.HALT
// that ends the program.
#ifndef TIDEPOOL_TB_REFMODEL_H
#define TIDEPOOL_TB_REFMODEL_H

#include <cstdint>
#include <string>

#include "program.h"

struct RefState {
    uint32_t pc;
    uint32_t x[32];                   // x[0] is always zero
    uint32_t scratch[SCRATCH_WORDS];  // the scratch window, one entry per word
    uint64_t instructions;            // how many instructions were executed
};

// Runs the program from reset until it stores to SYSCTL.HALT and leaves the
// final state in `state`. Returns false and sets `error` if the program does
// something the generator must never produce, such as an access outside the
// scratch window. That means a bug in the testbench, not in the DUT.
bool ref_run(const Program &program, RefState &state, std::string &error);

#endif
