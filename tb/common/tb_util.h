// Small helpers shared by the testbenches: argument parsing and the fault
// kinds a testbench can be asked to inject.
#ifndef TIDEPOOL_TB_UTIL_H
#define TIDEPOOL_TB_UTIL_H

#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>

// Exit codes. The harness relies on these to tell a failing test (1) from a
// run that could not be carried out at all (2).
const int EXIT_PASS = 0;
const int EXIT_TEST_FAILED = 1;
const int EXIT_USAGE = 2;

// Running FNV-1a checksum over 32-bit values. The testbenches print a checksum
// of their stimulus so two logs can be compared: equal checksums mean the two
// runs were given exactly the same stimulus.
const uint64_t CHECKSUM_START = 0xCBF29CE484222325ULL;

inline uint64_t checksum_add(uint64_t checksum, uint32_t value) {
    for (int shift = 0; shift < 32; shift += 8) {
        checksum ^= (value >> shift) & 0xFF;
        checksum *= 0x100000001B3ULL;
    }
    return checksum;
}

enum FaultKind {
    FAULT_NONE,
    FAULT_SCOREBOARD_MISMATCH,  // corrupt DUT state so the checker reports a mismatch
    FAULT_CPU_TRAP,             // plant an illegal instruction
    FAULT_WATCHDOG_TIMEOUT,     // make the DUT hang so the watchdog expires
    FAULT_SIM_CRASH             // kill the simulator process mid-run
};

struct TbArgs {
    std::string test;
    uint64_t seed;
    uint64_t cycle_budget;
    FaultKind fault;
};

inline bool parse_fault_kind(const char *text, FaultKind &kind) {
    if (strcmp(text, "none") == 0) {
        kind = FAULT_NONE;
    } else if (strcmp(text, "scoreboard_mismatch") == 0) {
        kind = FAULT_SCOREBOARD_MISMATCH;
    } else if (strcmp(text, "cpu_trap") == 0) {
        kind = FAULT_CPU_TRAP;
    } else if (strcmp(text, "watchdog_timeout") == 0) {
        kind = FAULT_WATCHDOG_TIMEOUT;
    } else if (strcmp(text, "sim_crash") == 0) {
        kind = FAULT_SIM_CRASH;
    } else {
        return false;
    }
    return true;
}

// Parses an unsigned decimal number. Rejects empty strings and trailing junk.
inline bool parse_u64(const char *text, uint64_t &value) {
    if (text[0] == '\0' || text[0] == '-') {
        return false;
    }
    char *end = nullptr;
    value = strtoull(text, &end, 10);
    return *end == '\0';
}

// Parses: --test NAME --seed N --cycle-budget N [--inject KIND]
// Arguments starting with '+' are Verilator plusargs and are skipped.
inline bool parse_tb_args(int argc, char **argv, TbArgs &args, std::string &error) {
    args.test = "";
    args.seed = 0;
    args.cycle_budget = 0;
    args.fault = FAULT_NONE;
    bool have_seed = false;

    for (int i = 1; i < argc; i++) {
        const char *arg = argv[i];
        if (arg[0] == '+') {
            continue;
        }
        if (i + 1 >= argc) {
            error = std::string("missing value for ") + arg;
            return false;
        }
        const char *value = argv[++i];
        if (strcmp(arg, "--test") == 0) {
            args.test = value;
        } else if (strcmp(arg, "--seed") == 0) {
            if (!parse_u64(value, args.seed)) {
                error = std::string("bad --seed value: ") + value;
                return false;
            }
            have_seed = true;
        } else if (strcmp(arg, "--cycle-budget") == 0) {
            if (!parse_u64(value, args.cycle_budget) || args.cycle_budget == 0) {
                error = std::string("bad --cycle-budget value: ") + value;
                return false;
            }
        } else if (strcmp(arg, "--inject") == 0) {
            if (!parse_fault_kind(value, args.fault)) {
                error = std::string("unknown fault kind: ") + value;
                return false;
            }
        } else {
            error = std::string("unknown argument: ") + arg;
            return false;
        }
    }

    if (args.test.empty()) {
        error = "--test is required";
        return false;
    }
    if (!have_seed) {
        error = "--seed is required";
        return false;
    }
    if (args.cycle_budget == 0) {
        error = "--cycle-budget is required";
        return false;
    }
    return true;
}

#endif
