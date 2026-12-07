// RV32I instruction encoding and decoding.
//
// The generator uses the encode_* functions to build instructions and the
// reference model uses the field extractors to take them apart again. The two
// directions are written separately on purpose: a mistake in one is caught by
// the other, or by the DUT disagreeing with the reference model.
//
// Layout of the six instruction formats (bit 31 on the left):
//
//   R:  funct7[31:25] rs2[24:20] rs1[19:15] funct3[14:12] rd[11:7] opcode[6:0]
//   I:  imm[11:0]              rs1         funct3        rd      opcode
//   S:  imm[11:5]     rs2      rs1         funct3        imm[4:0] opcode
//   B:  imm[12|10:5]  rs2      rs1         funct3        imm[4:1|11] opcode
//   U:  imm[31:12]                                       rd      opcode
//   J:  imm[20|10:1|11|19:12]                            rd      opcode
#ifndef TIDEPOOL_TB_RV32_H
#define TIDEPOOL_TB_RV32_H

#include <cstdint>

// Major opcodes (instruction bits 6:0).
const uint32_t OPCODE_LUI = 0x37;
const uint32_t OPCODE_AUIPC = 0x17;
const uint32_t OPCODE_JAL = 0x6F;
const uint32_t OPCODE_JALR = 0x67;
const uint32_t OPCODE_BRANCH = 0x63;
const uint32_t OPCODE_LOAD = 0x03;
const uint32_t OPCODE_STORE = 0x23;
const uint32_t OPCODE_OP_IMM = 0x13;  // register-immediate arithmetic
const uint32_t OPCODE_OP = 0x33;      // register-register arithmetic

// funct3 values for arithmetic. The same eight values are used by the
// register-immediate and register-register forms.
const uint32_t F3_ADD_SUB = 0;  // ADD, SUB (funct7 bit 5), ADDI
const uint32_t F3_SLL = 1;
const uint32_t F3_SLT = 2;
const uint32_t F3_SLTU = 3;
const uint32_t F3_XOR = 4;
const uint32_t F3_SRL_SRA = 5;  // SRL, or SRA when funct7 bit 5 is set
const uint32_t F3_OR = 6;
const uint32_t F3_AND = 7;

// funct3 values for branches.
const uint32_t F3_BEQ = 0;
const uint32_t F3_BNE = 1;
const uint32_t F3_BLT = 4;
const uint32_t F3_BGE = 5;
const uint32_t F3_BLTU = 6;
const uint32_t F3_BGEU = 7;

// funct3 values for loads and stores.
const uint32_t F3_BYTE = 0;    // LB, SB
const uint32_t F3_HALF = 1;    // LH, SH
const uint32_t F3_WORD = 2;    // LW, SW
const uint32_t F3_BYTE_U = 4;  // LBU
const uint32_t F3_HALF_U = 5;  // LHU

// funct7 value that selects SUB instead of ADD and SRA instead of SRL.
const uint32_t F7_ALTERNATE = 0x20;

// ---------------------------------------------------------------- encoding

inline uint32_t encode_r(uint32_t funct7, uint32_t rs2, uint32_t rs1, uint32_t funct3, uint32_t rd,
                         uint32_t opcode) {
    return (funct7 << 25) | (rs2 << 20) | (rs1 << 15) | (funct3 << 12) | (rd << 7) | opcode;
}

inline uint32_t encode_i(int32_t imm, uint32_t rs1, uint32_t funct3, uint32_t rd, uint32_t opcode) {
    uint32_t imm12 = (uint32_t)imm & 0xFFF;
    return (imm12 << 20) | (rs1 << 15) | (funct3 << 12) | (rd << 7) | opcode;
}

inline uint32_t encode_s(int32_t imm, uint32_t rs2, uint32_t rs1, uint32_t funct3, uint32_t opcode) {
    uint32_t imm12 = (uint32_t)imm & 0xFFF;
    uint32_t imm_high = imm12 >> 5;   // imm[11:5]
    uint32_t imm_low = imm12 & 0x1F;  // imm[4:0]
    return (imm_high << 25) | (rs2 << 20) | (rs1 << 15) | (funct3 << 12) | (imm_low << 7) | opcode;
}

// offset is in bytes, relative to the branch itself, and must be even.
inline uint32_t encode_b(int32_t offset, uint32_t rs2, uint32_t rs1, uint32_t funct3) {
    uint32_t imm = (uint32_t)offset;
    uint32_t bit12 = (imm >> 12) & 0x1;
    uint32_t bit11 = (imm >> 11) & 0x1;
    uint32_t bits10_5 = (imm >> 5) & 0x3F;
    uint32_t bits4_1 = (imm >> 1) & 0xF;
    return (bit12 << 31) | (bits10_5 << 25) | (rs2 << 20) | (rs1 << 15) | (funct3 << 12) |
           (bits4_1 << 8) | (bit11 << 7) | OPCODE_BRANCH;
}

// imm20 is the value placed in bits 31:12 of the result.
inline uint32_t encode_u(uint32_t imm20, uint32_t rd, uint32_t opcode) {
    return ((imm20 & 0xFFFFF) << 12) | (rd << 7) | opcode;
}

// offset is in bytes, relative to the jump itself, and must be even.
inline uint32_t encode_j(int32_t offset, uint32_t rd) {
    uint32_t imm = (uint32_t)offset;
    uint32_t bit20 = (imm >> 20) & 0x1;
    uint32_t bits19_12 = (imm >> 12) & 0xFF;
    uint32_t bit11 = (imm >> 11) & 0x1;
    uint32_t bits10_1 = (imm >> 1) & 0x3FF;
    return (bit20 << 31) | (bits10_1 << 21) | (bit11 << 20) | (bits19_12 << 12) | (rd << 7) |
           OPCODE_JAL;
}

// ---------------------------------------------------------------- decoding

inline uint32_t field_opcode(uint32_t insn) { return insn & 0x7F; }
inline uint32_t field_rd(uint32_t insn) { return (insn >> 7) & 0x1F; }
inline uint32_t field_funct3(uint32_t insn) { return (insn >> 12) & 0x7; }
inline uint32_t field_rs1(uint32_t insn) { return (insn >> 15) & 0x1F; }
inline uint32_t field_rs2(uint32_t insn) { return (insn >> 20) & 0x1F; }
inline uint32_t field_funct7(uint32_t insn) { return insn >> 25; }

// Treats the low `bits` bits of value as a two's-complement number.
inline int32_t sign_extend(uint32_t value, int bits) {
    uint32_t sign_bit = 1u << (bits - 1);
    return (int32_t)((value ^ sign_bit) - sign_bit);
}

inline int32_t imm_i(uint32_t insn) {
    return sign_extend(insn >> 20, 12);
}

inline int32_t imm_s(uint32_t insn) {
    uint32_t imm = ((insn >> 25) << 5) | ((insn >> 7) & 0x1F);
    return sign_extend(imm, 12);
}

inline int32_t imm_b(uint32_t insn) {
    uint32_t imm = (((insn >> 31) & 0x1) << 12) | (((insn >> 7) & 0x1) << 11) |
                   (((insn >> 25) & 0x3F) << 5) | (((insn >> 8) & 0xF) << 1);
    return sign_extend(imm, 13);
}

// The U-type immediate already sits in bits 31:12.
inline uint32_t imm_u(uint32_t insn) {
    return insn & 0xFFFFF000;
}

inline int32_t imm_j(uint32_t insn) {
    uint32_t imm = (((insn >> 31) & 0x1) << 20) | (((insn >> 12) & 0xFF) << 12) |
                   (((insn >> 20) & 0x1) << 11) | (((insn >> 21) & 0x3FF) << 1);
    return sign_extend(imm, 21);
}

#endif
