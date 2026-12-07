// SoC testbench: runs one seeded random-instruction test on soc_top.
//
//   Vsoc_top --test rand_mix --seed 42 --cycle-budget 7000000 [--inject KIND]
//
// What happens in a run:
//   1. Generate a random RV32I program from (test, seed).
//   2. Run it on the reference model to get the expected final state.
//   3. Load it into the DUT's ROM and clock the DUT until it raises `halt`.
//   4. Compare the DUT's registers and scratch memory with the expected state.
//
// Exit code: 0 the test passed, 1 the test failed, 2 the run could not start.
// Every failure line starts with "%Error:", the prefix Verilator itself uses,
// so the harness needs one rule to find the failure message in a log.
#include <csignal>
#include <cstdio>
#include <string>

#include <unistd.h>

#include "verilated.h"

#include "dut_access.h"
#include "prng.h"
#include "program.h"
#include "refmodel.h"
#include "rv32.h"
#include "tb_util.h"

// Bounds on how long the DUT takes per instruction, used for the watchdog and
// for placing an injected fault.
// Upper: measured on this SoC, arithmetic takes 4 clock cycles and loads and
// stores take 7, the slowest of anything the generator emits. A run that
// averages more than 8 cycles per instruction is therefore hung.
// Lower: every instruction is fetched over the bus and soc_top.v gives each
// bus transfer two cycles, so no instruction can take fewer than two.
const uint64_t MAX_CYCLES_PER_INSTRUCTION = 8;
const uint64_t MIN_CYCLES_PER_INSTRUCTION = 2;

const uint64_t RESET_CYCLES = 10;
const uint64_t HEARTBEAT_CYCLES = 1000000;
const int MAX_REPORTED_MISMATCHES = 8;

// Instruction words planted by fault injection.
const uint32_t ILLEGAL_INSTRUCTION = 0x00000000;  // all zeros is never a valid instruction
const uint32_t JUMP_TO_SELF = 0x0000006F;         // jal x0, 0

struct Sim {
    Vsoc_top *top;
    uint64_t cycles;
};

// Advances the DUT by one clock cycle.
static void tick(Sim &sim) {
    sim.top->clk = 0;
    sim.top->eval();
    sim.top->clk = 1;
    sim.top->eval();
    sim.cycles++;
}

// ------------------------------------------------------------ fault injection

// Where and when an injected fault is applied. Decided before the simulation
// starts, from a generator stream that is separate from the stimulus stream,
// so asking for a fault never changes the program under test.
struct FaultPlan {
    FaultKind kind;
    uint64_t cycle;         // the fault is applied just before this cycle
    uint32_t scratch_word;  // FAULT_SCOREBOARD_MISMATCH: which scratch word
    uint32_t bit;           // FAULT_SCOREBOARD_MISMATCH: which bit to flip
};

static FaultPlan plan_fault(const TbArgs &args, const Program &program,
                            uint64_t expected_instructions) {
    FaultPlan plan;
    plan.kind = args.fault;
    plan.cycle = 0;
    plan.scratch_word = 0;
    plan.bit = 0;
    if (plan.kind == FAULT_NONE) {
        return plan;
    }

    std::string label = "fault:" + args.test;
    Prng prng = prng_make(label.c_str(), args.seed);

    // The run lasts at least MIN_CYCLES_PER_INSTRUCTION cycles per instruction,
    // so any cycle below that product is certain to happen. Stopping 16
    // instructions short leaves room for the last pass through the loop tail,
    // which is where two of the faults take effect.
    uint64_t usable_instructions = 1;
    if (expected_instructions > 16) {
        usable_instructions = expected_instructions - 16;
    }
    uint64_t latest_cycle = usable_instructions * MIN_CYCLES_PER_INSTRUCTION;
    plan.cycle = RESET_CYCLES + 1 + prng_next(prng) % latest_cycle;

    // For a scoreboard mismatch, pick a scratch word that no store in the
    // program writes. The flipped bit can then never be overwritten, so the
    // end-of-test compare is certain to see it. The body has fewer instructions
    // than the window has words, so such a word always exists.
    uint32_t candidate = prng_below(prng, SCRATCH_WORDS);
    for (uint32_t tried = 0; tried < SCRATCH_WORDS; tried++) {
        if (!program.scratch_written[candidate]) {
            break;
        }
        candidate = (candidate + 1) % SCRATCH_WORDS;
    }
    plan.scratch_word = candidate;
    plan.bit = prng_below(prng, 32);
    return plan;
}

// Applies the planned fault to the running DUT. Each fault disturbs the
// simulation itself; the failure message then comes from the normal checking
// code further down, exactly as it would for a real bug.
static void apply_fault(Sim &sim, const FaultPlan &plan, const Program &program) {
    switch (plan.kind) {
    case FAULT_SCOREBOARD_MISMATCH: {
        // Flip one bit of RAM, as a faulty memory or a wrong write strobe would.
        uint32_t word = dut_read_ram_word(sim.top, plan.scratch_word);
        dut_write_ram_word(sim.top, plan.scratch_word, word ^ (1u << plan.bit));
        break;
    }
    case FAULT_CPU_TRAP:
        // Replace the first loop-tail instruction, which runs once per pass,
        // with an illegal one. The CPU raises `trap` the next time it gets there.
        dut_write_rom_word(sim.top, program.tail_start, ILLEGAL_INSTRUCTION);
        break;
    case FAULT_WATCHDOG_TIMEOUT:
        // Same place, but a jump to itself: the CPU spins and never halts.
        dut_write_rom_word(sim.top, program.tail_start, JUMP_TO_SELF);
        break;
    case FAULT_SIM_CRASH:
        // Kill this process the way the kernel's out-of-memory killer would:
        // no message, no exit code, the log just stops.
        fflush(stdout);
        kill(getpid(), SIGKILL);
        break;
    case FAULT_NONE:
        break;
    }
}

// ------------------------------------------------------------ running the DUT

// Puts the DUT in reset and loads the program and the scratch window through
// the backdoor.
static void reset_and_load(Sim &sim, const Program &program) {
    sim.top->clk = 0;
    sim.top->rst_n = 0;
    sim.top->strap = 0;
    sim.top->uart_rx = 1;  // idle level of a UART line

    // The first eval() runs the Verilog `initial` blocks, which clear the ROM.
    // The backdoor writes must come after it or they would be wiped.
    sim.top->eval();

    for (uint32_t i = 0; i < program.words.size(); i++) {
        dut_write_rom_word(sim.top, i, program.words[i]);
    }
    for (uint32_t i = 0; i < SCRATCH_WORDS; i++) {
        dut_write_ram_word(sim.top, i, program.scratch_init[i]);
    }

    for (uint64_t i = 0; i < RESET_CYCLES; i++) {
        tick(sim);
    }
    sim.top->rst_n = 1;
}

enum RunOutcome {
    RUN_HALTED,    // the program stored to SYSCTL.HALT
    RUN_TRAPPED,   // the CPU raised `trap`
    RUN_TIMED_OUT  // the watchdog expired first
};

static RunOutcome run_until_halt(Sim &sim, const Program &program, const FaultPlan &plan,
                                 uint64_t watchdog_cycles) {
    while (sim.cycles < watchdog_cycles) {
        if (plan.kind != FAULT_NONE && sim.cycles == plan.cycle) {
            apply_fault(sim, plan, program);
        }
        tick(sim);

        if (sim.top->halt) {
            return RUN_HALTED;
        }
        if (sim.top->trap) {
            return RUN_TRAPPED;
        }
        if (sim.cycles % HEARTBEAT_CYCLES == 0) {
            printf("[soc_tb] cycle %llu pc=0x%08x loops_left=%u\n", (unsigned long long)sim.cycles,
                   dut_read_pc(sim.top), dut_read_register(sim.top, REG_LOOP_COUNT));
        }
    }
    return RUN_TIMED_OUT;
}

// ------------------------------------------------------------ scoreboard

// Compares the DUT's final state with the reference model's. Prints one line
// per difference, up to a limit, and returns how many differences there are.
static int compare_state(Sim &sim, const RefState &expected) {
    int register_mismatches = 0;
    int memory_mismatches = 0;

    for (uint32_t reg = 0; reg < 32; reg++) {
        if (dut_read_register(sim.top, reg) != expected.x[reg]) {
            register_mismatches++;
        }
    }
    for (uint32_t word = 0; word < SCRATCH_WORDS; word++) {
        if (dut_read_ram_word(sim.top, word) != expected.scratch[word]) {
            memory_mismatches++;
        }
    }

    int total = register_mismatches + memory_mismatches;
    if (total == 0) {
        printf("[soc_tb] scoreboard: 32 registers and %u scratch words match\n", SCRATCH_WORDS);
        return 0;
    }

    printf("%%Error: [soc_tb] scoreboard: %d register and %d scratch memory mismatches at cycle "
           "%llu\n",
           register_mismatches, memory_mismatches, (unsigned long long)sim.cycles);

    int reported = 0;
    for (uint32_t reg = 0; reg < 32 && reported < MAX_REPORTED_MISMATCHES; reg++) {
        uint32_t actual = dut_read_register(sim.top, reg);
        if (actual != expected.x[reg]) {
            printf("%%Error: [soc_tb]   x%u expected 0x%08x actual 0x%08x\n", reg, expected.x[reg],
                   actual);
            reported++;
        }
    }
    for (uint32_t word = 0; word < SCRATCH_WORDS && reported < MAX_REPORTED_MISMATCHES; word++) {
        uint32_t actual = dut_read_ram_word(sim.top, word);
        if (actual != expected.scratch[word]) {
            printf("%%Error: [soc_tb]   mem[0x%08x] expected 0x%08x actual 0x%08x\n",
                   SCRATCH_BASE + word * 4, expected.scratch[word], actual);
            reported++;
        }
    }
    if (reported < total) {
        printf("%%Error: [soc_tb]   (%d more not shown)\n", total - reported);
    }
    return total;
}

// Counts how many different values x1..x31 hold at the end of the program.
// This is a health check on the stimulus, not on the DUT: a low number would
// mean the random program collapsed into a trivial state (all zeros, say) and
// most of the run tested nothing new.
static int count_distinct_registers(const RefState &state) {
    int distinct = 0;
    for (uint32_t reg = 1; reg < 32; reg++) {
        bool seen_before = false;
        for (uint32_t earlier = 1; earlier < reg; earlier++) {
            if (state.x[earlier] == state.x[reg]) {
                seen_before = true;
                break;
            }
        }
        if (!seen_before) {
            distinct++;
        }
    }
    return distinct;
}

// Checksum of everything the generator produced: the program and the initial
// scratch contents.
static uint64_t stimulus_checksum(const Program &program) {
    uint64_t checksum = CHECKSUM_START;
    for (size_t i = 0; i < program.words.size(); i++) {
        checksum = checksum_add(checksum, program.words[i]);
    }
    for (uint32_t i = 0; i < SCRATCH_WORDS; i++) {
        checksum = checksum_add(checksum, program.scratch_init[i]);
    }
    return checksum;
}

// ------------------------------------------------------------ main

int main(int argc, char **argv) {
    // Line-buffer stdout so the log is complete up to the last line even if
    // the process is killed.
    setvbuf(stdout, nullptr, _IOLBF, 0);

    TbArgs args;
    std::string error;
    if (!parse_tb_args(argc, argv, args, error)) {
        fprintf(stderr, "soc_tb: %s\n", error.c_str());
        return EXIT_USAGE;
    }
    Mix mix;
    if (!mix_for_test(args.test, mix)) {
        fprintf(stderr, "soc_tb: unknown test: %s\n", args.test.c_str());
        return EXIT_USAGE;
    }

    // 1. Generate the program. The cycle budget is turned into a loop count
    // using the measured cost of one pass through the body for this mix.
    uint64_t iterations = args.cycle_budget / mix.cycles_per_pass;
    if (iterations < 1) {
        iterations = 1;
    }
    if (iterations > 0x7FFFFFFF) {
        fprintf(stderr, "soc_tb: --cycle-budget is too large\n");
        return EXIT_USAGE;
    }
    Prng prng = prng_make(args.test.c_str(), args.seed);
    Program program;
    generate_program(mix, prng, (uint32_t)iterations, program);

    printf("[soc_tb] test=%s seed=%llu cycle_budget=%llu\n", args.test.c_str(),
           (unsigned long long)args.seed, (unsigned long long)args.cycle_budget);
    printf("[soc_tb] program: %zu words, %u body instructions, %u loop iterations, stimulus "
           "checksum %016llx\n",
           program.words.size(), BODY_INSTRUCTIONS, program.iterations,
           (unsigned long long)stimulus_checksum(program));

    // 2. Run the reference model.
    RefState expected;
    if (!ref_run(program, expected, error)) {
        fprintf(stderr, "soc_tb: reference model rejected the program: %s\n", error.c_str());
        return EXIT_USAGE;
    }
    printf("[soc_tb] reference model executed %llu instructions, final state has %d distinct "
           "values in x1..x31\n",
           (unsigned long long)expected.instructions, count_distinct_registers(expected));

    // 3. Simulate the DUT.
    uint64_t watchdog_cycles =
        RESET_CYCLES + expected.instructions * MAX_CYCLES_PER_INSTRUCTION + 1000;
    FaultPlan plan = plan_fault(args, program, expected.instructions);

    Verilated::commandArgs(argc, argv);
    Sim sim;
    sim.top = new Vsoc_top;
    sim.cycles = 0;
    reset_and_load(sim, program);
    printf("[soc_tb] reset released at cycle %llu, watchdog at %llu cycles\n",
           (unsigned long long)sim.cycles, (unsigned long long)watchdog_cycles);

    RunOutcome outcome = run_until_halt(sim, program, plan, watchdog_cycles);

    // 4. Check the result.
    const char *reason = "";
    bool passed = false;
    switch (outcome) {
    case RUN_HALTED: {
        double cycles_per_instruction = (double)sim.cycles / (double)expected.instructions;
        printf("[soc_tb] halt at cycle %llu (%.2f cycles per instruction)\n",
               (unsigned long long)sim.cycles, cycles_per_instruction);
        int mismatches = compare_state(sim, expected);
        passed = (mismatches == 0);
        if (!passed) {
            reason = "scoreboard_mismatch";
        }
        break;
    }
    case RUN_TRAPPED: {
        uint32_t pc = dut_read_pc(sim.top);
        uint32_t insn = 0;
        if (pc / 4 < ROM_SIZE / 4) {
            insn = dut_read_rom_word(sim.top, pc / 4);
        }
        printf("%%Error: [soc_tb] CPU trap at cycle %llu pc=0x%08x insn=0x%08x "
               "(illegal instruction or misaligned access)\n",
               (unsigned long long)sim.cycles, pc, insn);
        reason = "cpu_trap";
        break;
    }
    case RUN_TIMED_OUT:
        printf("%%Error: [soc_tb] watchdog: no halt after %llu cycles, last pc=0x%08x "
               "loops_left=%u\n",
               (unsigned long long)sim.cycles, dut_read_pc(sim.top),
               dut_read_register(sim.top, REG_LOOP_COUNT));
        reason = "watchdog_timeout";
        break;
    }

    sim.top->final();
    delete sim.top;

    if (passed) {
        printf("[soc_tb] PASS\n");
        printf("TB_RESULT status=pass cycles=%llu instructions=%llu\n",
               (unsigned long long)sim.cycles, (unsigned long long)expected.instructions);
        return EXIT_PASS;
    }
    printf("[soc_tb] FAIL\n");
    printf("TB_RESULT status=fail cycles=%llu instructions=%llu reason=%s\n",
           (unsigned long long)sim.cycles, (unsigned long long)expected.instructions, reason);
    return EXIT_TEST_FAILED;
}
