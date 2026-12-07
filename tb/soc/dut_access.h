// Backdoor access to state inside the Verilated SoC.
//
// Verilator flattens the design hierarchy into one C++ struct and joins the
// instance names with "__DOT__". Those generated names are kept in this one
// file so the rest of the testbench does not depend on them. The signals are
// made visible by tb/soc/soc.vlt.
#ifndef TIDEPOOL_TB_DUT_ACCESS_H
#define TIDEPOOL_TB_DUT_ACCESS_H

#include <cstdint>

#include "Vsoc_top.h"
#include "Vsoc_top___024root.h"

// Reads CPU register x<index>.
inline uint32_t dut_read_register(Vsoc_top *top, uint32_t index) {
    return top->rootp->soc_top__DOT__u_cpu__DOT__cpuregs[index];
}

inline uint32_t dut_read_pc(Vsoc_top *top) {
    return top->rootp->soc_top__DOT__u_cpu__DOT__reg_pc;
}

// ROM and RAM are arrays of 32-bit words. The index is the word number, which
// is the byte address minus the region base, divided by four.
inline uint32_t dut_read_rom_word(Vsoc_top *top, uint32_t word_index) {
    return top->rootp->soc_top__DOT__u_rom__DOT__mem[word_index];
}

inline void dut_write_rom_word(Vsoc_top *top, uint32_t word_index, uint32_t value) {
    top->rootp->soc_top__DOT__u_rom__DOT__mem[word_index] = value;
}

inline uint32_t dut_read_ram_word(Vsoc_top *top, uint32_t word_index) {
    return top->rootp->soc_top__DOT__u_ram__DOT__mem[word_index];
}

inline void dut_write_ram_word(Vsoc_top *top, uint32_t word_index, uint32_t value) {
    top->rootp->soc_top__DOT__u_ram__DOT__mem[word_index] = value;
}

#endif
