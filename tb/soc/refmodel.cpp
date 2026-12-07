// Reference model. See refmodel.h.
#include "refmodel.h"

#include <cstdio>

#include "rv32.h"

static std::string hex32(uint32_t value) {
    char text[16];
    snprintf(text, sizeof text, "0x%08x", value);
    return text;
}

// Shifts right and fills the vacated bits with copies of the sign bit. Written
// out by hand because >> on a negative signed value was implementation-defined
// before C++20.
static uint32_t shift_right_arithmetic(uint32_t value, uint32_t amount) {
    uint32_t shifted = value >> amount;
    bool negative = (value & 0x80000000u) != 0;
    if (negative && amount > 0) {
        uint32_t sign_fill = ~(0xFFFFFFFFu >> amount);
        shifted |= sign_fill;
    }
    return shifted;
}

// The arithmetic shared by the register-register and register-immediate
// instructions. `alternate` selects SUB instead of ADD and SRA instead of SRL.
static uint32_t alu(uint32_t funct3, bool alternate, uint32_t a, uint32_t b) {
    uint32_t shift_amount = b & 31;
    switch (funct3) {
    case F3_ADD_SUB:
        if (alternate) {
            return a - b;
        }
        return a + b;
    case F3_SLL:
        return a << shift_amount;
    case F3_SLT:
        if ((int32_t)a < (int32_t)b) {
            return 1;
        }
        return 0;
    case F3_SLTU:
        if (a < b) {
            return 1;
        }
        return 0;
    case F3_XOR:
        return a ^ b;
    case F3_SRL_SRA:
        if (alternate) {
            return shift_right_arithmetic(a, shift_amount);
        }
        return a >> shift_amount;
    case F3_OR:
        return a | b;
    default:  // F3_AND
        return a & b;
    }
}

static bool branch_taken(uint32_t funct3, uint32_t a, uint32_t b, bool &taken) {
    switch (funct3) {
    case F3_BEQ:
        taken = (a == b);
        return true;
    case F3_BNE:
        taken = (a != b);
        return true;
    case F3_BLT:
        taken = ((int32_t)a < (int32_t)b);
        return true;
    case F3_BGE:
        taken = ((int32_t)a >= (int32_t)b);
        return true;
    case F3_BLTU:
        taken = (a < b);
        return true;
    case F3_BGEU:
        taken = (a >= b);
        return true;
    default:
        return false;
    }
}

// Checks that an access lies inside the scratch window and is aligned, and
// converts the address into a byte offset from the start of the window.
static bool scratch_offset(uint32_t address, uint32_t access_bytes, uint32_t &offset,
                           std::string &error) {
    if (address < SCRATCH_BASE || address - SCRATCH_BASE > SCRATCH_BYTES - access_bytes) {
        error = "access outside the scratch window at " + hex32(address);
        return false;
    }
    offset = address - SCRATCH_BASE;
    if (offset % access_bytes != 0) {
        error = "misaligned access at " + hex32(address);
        return false;
    }
    return true;
}

// Memory is little-endian: byte 0 of a word is its least significant byte, so
// the byte at offset n within a word is found by shifting right 8*n bits.
static bool load(const RefState &state, uint32_t address, uint32_t funct3, uint32_t &value,
                 std::string &error) {
    uint32_t access_bytes = 4;
    if (funct3 == F3_BYTE || funct3 == F3_BYTE_U) {
        access_bytes = 1;
    } else if (funct3 == F3_HALF || funct3 == F3_HALF_U) {
        access_bytes = 2;
    }

    uint32_t offset = 0;
    if (!scratch_offset(address, access_bytes, offset, error)) {
        return false;
    }
    uint32_t word = state.scratch[offset / 4];
    uint32_t shift = (offset % 4) * 8;

    switch (funct3) {
    case F3_BYTE:
        value = (uint32_t)sign_extend((word >> shift) & 0xFF, 8);
        return true;
    case F3_BYTE_U:
        value = (word >> shift) & 0xFF;
        return true;
    case F3_HALF:
        value = (uint32_t)sign_extend((word >> shift) & 0xFFFF, 16);
        return true;
    case F3_HALF_U:
        value = (word >> shift) & 0xFFFF;
        return true;
    case F3_WORD:
        value = word;
        return true;
    default:
        error = "unknown load width";
        return false;
    }
}

static bool store(RefState &state, uint32_t address, uint32_t funct3, uint32_t value,
                  std::string &error) {
    uint32_t access_bytes = 4;
    uint32_t value_mask = 0xFFFFFFFFu;
    switch (funct3) {
    case F3_BYTE:
        access_bytes = 1;
        value_mask = 0xFF;
        break;
    case F3_HALF:
        access_bytes = 2;
        value_mask = 0xFFFF;
        break;
    case F3_WORD:
        break;
    default:
        error = "unknown store width";
        return false;
    }

    uint32_t offset = 0;
    if (!scratch_offset(address, access_bytes, offset, error)) {
        return false;
    }
    uint32_t shift = (offset % 4) * 8;
    uint32_t word_mask = value_mask << shift;
    uint32_t old_word = state.scratch[offset / 4];
    state.scratch[offset / 4] = (old_word & ~word_mask) | ((value << shift) & word_mask);
    return true;
}

bool ref_run(const Program &program, RefState &state, std::string &error) {
    state.pc = ROM_BASE;
    state.instructions = 0;
    for (uint32_t i = 0; i < 32; i++) {
        state.x[i] = 0;
    }
    for (uint32_t i = 0; i < SCRATCH_WORDS; i++) {
        state.scratch[i] = program.scratch_init[i];
    }

    // Every pass through the loop executes at most the body plus the three
    // tail instructions. Going over this bound means the program is not
    // terminating, which the generator is supposed to make impossible.
    uint64_t instruction_limit =
        (uint64_t)program.iterations * (BODY_INSTRUCTIONS + 3) + program.words.size();

    while (true) {
        if (state.instructions > instruction_limit) {
            error = "program did not halt within the expected number of instructions";
            return false;
        }
        uint32_t word_index = (state.pc - ROM_BASE) / 4;
        if (state.pc % 4 != 0 || word_index >= program.words.size()) {
            error = "pc left the program: " + hex32(state.pc);
            return false;
        }

        uint32_t insn = program.words[word_index];
        uint32_t rd = field_rd(insn);
        uint32_t funct3 = field_funct3(insn);
        uint32_t a = state.x[field_rs1(insn)];
        uint32_t b = state.x[field_rs2(insn)];
        bool alternate = (field_funct7(insn) == F7_ALTERNATE);

        // Defaults: fall through to the next instruction and write nothing.
        uint32_t next_pc = state.pc + 4;
        uint32_t result = 0;
        bool writes_rd = false;

        switch (field_opcode(insn)) {
        case OPCODE_LUI:
            result = imm_u(insn);
            writes_rd = true;
            break;

        case OPCODE_AUIPC:
            result = state.pc + imm_u(insn);
            writes_rd = true;
            break;

        case OPCODE_JAL:
            result = state.pc + 4;  // link: address of the next instruction
            writes_rd = true;
            next_pc = state.pc + (uint32_t)imm_j(insn);
            break;

        case OPCODE_JALR:
            result = state.pc + 4;
            writes_rd = true;
            next_pc = (a + (uint32_t)imm_i(insn)) & ~1u;  // the ISA clears bit 0
            break;

        case OPCODE_BRANCH: {
            bool taken = false;
            if (!branch_taken(funct3, a, b, taken)) {
                error = "unknown branch type at " + hex32(state.pc);
                return false;
            }
            if (taken) {
                next_pc = state.pc + (uint32_t)imm_b(insn);
            }
            break;
        }

        case OPCODE_LOAD: {
            uint32_t address = a + (uint32_t)imm_i(insn);
            if (!load(state, address, funct3, result, error)) {
                return false;
            }
            writes_rd = true;
            break;
        }

        case OPCODE_STORE: {
            uint32_t address = a + (uint32_t)imm_s(insn);
            if (address == SYSCTL_HALT_ADDR) {
                state.instructions++;
                return true;  // the program is finished
            }
            if (!store(state, address, funct3, b, error)) {
                return false;
            }
            break;
        }

        case OPCODE_OP_IMM: {
            // Only the shifts look at the "alternate" bit here. For ADDI and
            // the others, the same bit is just part of the immediate.
            bool is_right_shift = (funct3 == F3_SRL_SRA);
            result = alu(funct3, is_right_shift && alternate, a, (uint32_t)imm_i(insn));
            writes_rd = true;
            break;
        }

        case OPCODE_OP:
            result = alu(funct3, alternate, a, b);
            writes_rd = true;
            break;

        default:
            error = "unknown opcode at " + hex32(state.pc) + ": " + hex32(insn);
            return false;
        }

        if (writes_rd && rd != 0) {
            state.x[rd] = result;  // x0 is hard-wired to zero
        }
        state.pc = next_pc;
        state.instructions++;
    }
}
