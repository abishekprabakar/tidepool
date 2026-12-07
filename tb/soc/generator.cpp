// Random RV32I program generator. See program.h for the program layout.
#include "program.h"

#include "rv32.h"

bool mix_for_test(const std::string &test, Mix &mix) {
    // Weights: reg, imm, upper, load, store, branch, jump. Then cycles per pass.
    if (test == "rand_alu") {
        mix = Mix{50, 40, 10, 0, 0, 0, 0, 4010};
    } else if (test == "rand_mem") {
        mix = Mix{25, 20, 5, 25, 25, 0, 0, 5520};
    } else if (test == "rand_branch") {
        mix = Mix{30, 25, 5, 0, 0, 30, 10, 3110};
    } else if (test == "rand_mix") {
        mix = Mix{25, 20, 5, 15, 15, 15, 5, 4200};
    } else {
        return false;
    }
    return true;
}

// Destination register for a body instruction: x0..x28. Picking x0 now and
// then checks that writes to x0 are discarded.
static uint32_t random_dest(Prng &prng) {
    return prng_below(prng, NUM_FREE_REGS);
}

// Source register: any of x0..x31. Reading a reserved register is harmless.
static uint32_t random_source(Prng &prng) {
    return prng_below(prng, 32);
}

// Emits LUI + ADDI to load a 32-bit constant. Always two instructions, so the
// prologue has a fixed length.
static void emit_load_constant(std::vector<uint32_t> &words, uint32_t reg, uint32_t value) {
    uint32_t upper = value >> 12;
    uint32_t lower = value & 0xFFF;
    // ADDI sign-extends its 12-bit immediate. When bit 11 is set it subtracts,
    // so the upper part is rounded up by one to compensate.
    if (lower >= 0x800) {
        upper = (upper + 1) & 0xFFFFF;
    }
    words.push_back(encode_u(upper, reg, OPCODE_LUI));
    words.push_back(encode_i(sign_extend(lower, 12), reg, F3_ADD_SUB, reg, OPCODE_OP_IMM));
}

static uint32_t random_alu_reg(Prng &prng) {
    uint32_t rd = random_dest(prng);
    uint32_t rs1 = random_source(prng);
    uint32_t rs2 = random_source(prng);
    switch (prng_below(prng, 10)) {
    case 0:
        return encode_r(0, rs2, rs1, F3_ADD_SUB, rd, OPCODE_OP);  // ADD
    case 1:
        return encode_r(F7_ALTERNATE, rs2, rs1, F3_ADD_SUB, rd, OPCODE_OP);  // SUB
    case 2:
        return encode_r(0, rs2, rs1, F3_SLL, rd, OPCODE_OP);
    case 3:
        return encode_r(0, rs2, rs1, F3_SLT, rd, OPCODE_OP);
    case 4:
        return encode_r(0, rs2, rs1, F3_SLTU, rd, OPCODE_OP);
    case 5:
        return encode_r(0, rs2, rs1, F3_XOR, rd, OPCODE_OP);
    case 6:
        return encode_r(0, rs2, rs1, F3_SRL_SRA, rd, OPCODE_OP);  // SRL
    case 7:
        return encode_r(F7_ALTERNATE, rs2, rs1, F3_SRL_SRA, rd, OPCODE_OP);  // SRA
    case 8:
        return encode_r(0, rs2, rs1, F3_OR, rd, OPCODE_OP);
    default:
        return encode_r(0, rs2, rs1, F3_AND, rd, OPCODE_OP);
    }
}

static uint32_t random_alu_imm(Prng &prng) {
    uint32_t rd = random_dest(prng);
    uint32_t rs1 = random_source(prng);
    int32_t imm = sign_extend(prng_below(prng, 4096), 12);  // -2048..2047
    int32_t shift_amount = (int32_t)prng_below(prng, 32);
    switch (prng_below(prng, 9)) {
    case 0:
        return encode_i(imm, rs1, F3_ADD_SUB, rd, OPCODE_OP_IMM);  // ADDI
    case 1:
        return encode_i(imm, rs1, F3_SLT, rd, OPCODE_OP_IMM);
    case 2:
        return encode_i(imm, rs1, F3_SLTU, rd, OPCODE_OP_IMM);
    case 3:
        return encode_i(imm, rs1, F3_XOR, rd, OPCODE_OP_IMM);
    case 4:
        return encode_i(imm, rs1, F3_OR, rd, OPCODE_OP_IMM);
    case 5:
        return encode_i(imm, rs1, F3_AND, rd, OPCODE_OP_IMM);
    case 6:
        return encode_i(shift_amount, rs1, F3_SLL, rd, OPCODE_OP_IMM);  // SLLI
    case 7:
        return encode_i(shift_amount, rs1, F3_SRL_SRA, rd, OPCODE_OP_IMM);  // SRLI
    default:
        // SRAI: the shift amount is in imm[4:0] and imm[11:5] holds 0x20.
        return encode_i((int32_t)(F7_ALTERNATE << 5) | shift_amount, rs1, F3_SRL_SRA, rd,
                        OPCODE_OP_IMM);
    }
}

static uint32_t random_upper(Prng &prng) {
    uint32_t rd = random_dest(prng);
    uint32_t imm20 = prng_below(prng, 1u << 20);
    if (prng_below(prng, 2) == 0) {
        return encode_u(imm20, rd, OPCODE_LUI);
    }
    return encode_u(imm20, rd, OPCODE_AUIPC);
}

// Picks a byte offset inside the scratch window, aligned to the access size.
// The SoC traps on a misaligned access, so alignment is part of "safe".
static uint32_t random_scratch_offset(Prng &prng, uint32_t access_bytes) {
    uint32_t offset = prng_below(prng, SCRATCH_BYTES);
    return offset - (offset % access_bytes);
}

static uint32_t random_load(Prng &prng) {
    uint32_t rd = random_dest(prng);
    uint32_t funct3 = F3_WORD;
    uint32_t access_bytes = 4;
    switch (prng_below(prng, 5)) {
    case 0:
        funct3 = F3_BYTE;
        access_bytes = 1;
        break;
    case 1:
        funct3 = F3_HALF;
        access_bytes = 2;
        break;
    case 2:
        funct3 = F3_WORD;
        access_bytes = 4;
        break;
    case 3:
        funct3 = F3_BYTE_U;
        access_bytes = 1;
        break;
    default:
        funct3 = F3_HALF_U;
        access_bytes = 2;
        break;
    }
    uint32_t offset = random_scratch_offset(prng, access_bytes);
    // x30 points at the middle of the window, so the immediate is offset - 2048.
    int32_t imm = (int32_t)offset - 2048;
    return encode_i(imm, REG_DATA_BASE, funct3, rd, OPCODE_LOAD);
}

static uint32_t random_store(Prng &prng, Program &program) {
    uint32_t rs2 = random_source(prng);
    uint32_t funct3 = F3_WORD;
    uint32_t access_bytes = 4;
    switch (prng_below(prng, 3)) {
    case 0:
        funct3 = F3_BYTE;
        access_bytes = 1;
        break;
    case 1:
        funct3 = F3_HALF;
        access_bytes = 2;
        break;
    default:
        funct3 = F3_WORD;
        access_bytes = 4;
        break;
    }
    uint32_t offset = random_scratch_offset(prng, access_bytes);
    program.scratch_written[offset / 4] = true;
    int32_t imm = (int32_t)offset - 2048;
    return encode_s(imm, rs2, REG_DATA_BASE, funct3, OPCODE_STORE);
}

// Picks where a branch or jump at body position `index` lands: between 1 and
// MAX_SKIP + 1 instructions ahead, but never past the loop tail. Control flow
// in the body only moves forward, so the loop tail is always reached and the
// program always terminates.
static uint32_t random_forward_target(Prng &prng, uint32_t index) {
    uint32_t target = index + 1 + prng_below(prng, MAX_SKIP + 1);
    if (target > BODY_INSTRUCTIONS) {
        target = BODY_INSTRUCTIONS;
    }
    return target;
}

static uint32_t random_branch(Prng &prng, uint32_t index) {
    uint32_t rs1 = random_source(prng);
    uint32_t rs2 = random_source(prng);
    // Two random 32-bit values are almost never equal, so BEQ would almost
    // never be taken. Comparing a register with itself one time in four gives
    // both outcomes for every branch type.
    if (prng_below(prng, 4) == 0) {
        rs2 = rs1;
    }
    uint32_t funct3 = F3_BEQ;
    switch (prng_below(prng, 6)) {
    case 0:
        funct3 = F3_BEQ;
        break;
    case 1:
        funct3 = F3_BNE;
        break;
    case 2:
        funct3 = F3_BLT;
        break;
    case 3:
        funct3 = F3_BGE;
        break;
    case 4:
        funct3 = F3_BLTU;
        break;
    default:
        funct3 = F3_BGEU;
        break;
    }
    uint32_t target = random_forward_target(prng, index);
    int32_t offset = (int32_t)(target - index) * 4;
    return encode_b(offset, rs2, rs1, funct3);
}

static uint32_t random_jump(Prng &prng, uint32_t index) {
    uint32_t rd = random_dest(prng);
    uint32_t target = random_forward_target(prng, index);
    if (prng_below(prng, 2) == 0) {
        int32_t offset = (int32_t)(target - index) * 4;
        return encode_j(offset, rd);  // JAL: target is relative to the jump
    }
    // JALR: target is x29 + imm. x29 holds the body address plus 2048, so the
    // immediate for body position `target` is 4*target - 2048.
    int32_t imm = (int32_t)(target * 4) - 2048;
    return encode_i(imm, REG_CODE_BASE, 0, rd, OPCODE_JALR);
}

// Picks an instruction class according to the mix weights, then a random
// instruction of that class.
static uint32_t random_instruction(const Mix &mix, Prng &prng, uint32_t index, Program &program) {
    uint32_t total = mix.alu_reg + mix.alu_imm + mix.upper + mix.load + mix.store + mix.branch +
                     mix.jump;
    uint32_t pick = prng_below(prng, total);

    if (pick < mix.alu_reg) {
        return random_alu_reg(prng);
    }
    pick -= mix.alu_reg;
    if (pick < mix.alu_imm) {
        return random_alu_imm(prng);
    }
    pick -= mix.alu_imm;
    if (pick < mix.upper) {
        return random_upper(prng);
    }
    pick -= mix.upper;
    if (pick < mix.load) {
        return random_load(prng);
    }
    pick -= mix.load;
    if (pick < mix.store) {
        return random_store(prng, program);
    }
    pick -= mix.store;
    if (pick < mix.branch) {
        return random_branch(prng, index);
    }
    return random_jump(prng, index);
}

void generate_program(const Mix &mix, Prng &prng, uint32_t iterations, Program &program) {
    program.words.clear();
    program.iterations = iterations;

    for (uint32_t i = 0; i < SCRATCH_WORDS; i++) {
        program.scratch_init[i] = prng_u32(prng);
        program.scratch_written[i] = false;
    }

    // Prologue: two instructions per register, x1..x31. Its length is fixed,
    // so the body address is known before the prologue is emitted.
    const uint32_t prologue_words = 2 * 31;
    program.body_start = prologue_words;
    uint32_t body_address = ROM_BASE + program.body_start * 4;

    for (uint32_t reg = 1; reg < NUM_FREE_REGS; reg++) {
        emit_load_constant(program.words, reg, prng_u32(prng));
    }
    emit_load_constant(program.words, REG_CODE_BASE, body_address + 2048);
    emit_load_constant(program.words, REG_DATA_BASE, SCRATCH_BASE + 2048);
    emit_load_constant(program.words, REG_LOOP_COUNT, iterations);

    // Body.
    for (uint32_t index = 0; index < BODY_INSTRUCTIONS; index++) {
        program.words.push_back(random_instruction(mix, prng, index, program));
    }

    // Loop tail:
    //     addi x31, x31, -1
    //     beq  x31, x0, +8      leave the loop when the count reaches zero
    //     jal  x0, body         otherwise run the body again
    program.tail_start = (uint32_t)program.words.size();
    program.words.push_back(
        encode_i(-1, REG_LOOP_COUNT, F3_ADD_SUB, REG_LOOP_COUNT, OPCODE_OP_IMM));
    program.words.push_back(encode_b(8, 0, REG_LOOP_COUNT, F3_BEQ));
    uint32_t jump_back_index = (uint32_t)program.words.size();
    int32_t jump_back_offset = ((int32_t)program.body_start - (int32_t)jump_back_index) * 4;
    program.words.push_back(encode_j(jump_back_offset, 0));

    // Epilogue: write 0 to SYSCTL.HALT, which raises the SoC's halt output.
    // x30 is free to reuse here because the body is finished. The low 12 bits
    // of the HALT address are below 0x800, so no rounding of the upper part is
    // needed.
    uint32_t halt_upper = SYSCTL_HALT_ADDR >> 12;
    int32_t halt_lower = (int32_t)(SYSCTL_HALT_ADDR & 0xFFF);
    program.words.push_back(encode_u(halt_upper, REG_DATA_BASE, OPCODE_LUI));
    program.words.push_back(encode_s(halt_lower, 0, REG_DATA_BASE, F3_WORD, OPCODE_STORE));
    program.words.push_back(encode_j(0, 0));  // jump to self until the testbench stops
}
