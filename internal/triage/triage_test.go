package triage

import (
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/harness"
)

// The messages in these tests are real ones, copied from logs of the two
// testbenches, the harness, the worker and the coordinator.

func TestNormalizeReplacesTheVariableParts(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "cycle number and hex values",
			message: "%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000 (illegal instruction or misaligned access)",
			want:    "%Error: [soc_tb] CPU trap at cycle <n> pc=<hex> insn=<hex> (illegal instruction or misaligned access)",
		},
		{
			name:    "several numbers, and digits inside names left alone",
			message: "%Error: [sha256_tb] timeout: IRQ_STATUS.DONE not set 200 cycles after START (message 258, block 0 of 1, cycle 52569)",
			want:    "%Error: [sha256_tb] timeout: IRQ_STATUS.DONE not set <n> cycles after START (message <n>, block <n> of <n>, cycle <n>)",
		},
		{
			name:    "numbers in brackets",
			message: "%Error: [sha256_tb] digest mismatch for message 1585 (25 bytes, 1 blocks) at cycle 152260",
			want:    "%Error: [sha256_tb] digest mismatch for message <n> (<n> bytes, <n> blocks) at cycle <n>",
		},
		{
			name:    "key=value pairs",
			message: "%Error: [soc_tb] watchdog: no halt after 338090 cycles, last pc=0x00001098 loops_left=59",
			want:    "%Error: [soc_tb] watchdog: no halt after <n> cycles, last pc=<hex> loops_left=<n>",
		},
		{
			name:    "a duration keeps its unit",
			message: "%Error: [harness] simulator terminated by signal: killed, after 0.008s",
			want:    "%Error: [harness] simulator terminated by signal: killed, after <n>s",
		},
		{
			name:    "a whole number with a unit",
			message: "%Error: [harness] wall-clock limit of 120s exceeded, simulator killed",
			want:    "%Error: [harness] wall-clock limit of <n>s exceeded, simulator killed",
		},
		{
			name:    "an absolute path with line and column",
			message: "%Error: [harness] model build failed for testbench sha256 after 2 compile runs: %Error: /work/dut/rv-secure-boot-soc/rtl/sha256_accel.v:57:1: syntax error, unexpected endmodule",
			want:    "%Error: [harness] model build failed for testbench sha256 after <n> compile runs: %Error: <path>:<n>:<n>: syntax error, unexpected endmodule",
		},
		{
			name:    "a container id",
			message: "%Error: [coordinator] no result after 3 attempts; every worker that took the job stopped responding, the last one was 4124af43388d",
			want:    "%Error: [coordinator] no result after <n> attempts; every worker that took the job stopped responding, the last one was <hex>",
		},
		{
			name:    "a path that contains a hash",
			message: "%Error: [worker] could not run the test: start simulator /build/models/soc-12023d752d2b5ddf/Vsoc_top: exec format error",
			want:    "%Error: [worker] could not run the test: start simulator <path>: exec format error",
		},
		{
			name:    "a register name keeps its number, the values do not",
			message: "%Error: [soc_tb]   x12 expected 0x0000002a actual 0x0000002b",
			want:    "%Error: [soc_tb] x12 expected <hex> actual <hex>",
		},
		{
			name:    "a hex value inside square brackets",
			message: "%Error: [soc_tb]   mem[0x40000010] expected 0x00000000 actual 0xffffffff",
			want:    "%Error: [soc_tb] mem[<hex>] expected <hex> actual <hex>",
		},
		{
			name:    "a relative path",
			message: "tb/common/prng.h:12:5: error: unknown type name 'uint65_t'",
			want:    "<path>:<n>:<n>: error: unknown type name 'uint65_t'",
		},
		{
			name:    "a full stop after a path ends the sentence",
			message: "cannot open ../tb/soc/soc.vlt.",
			want:    "cannot open <path>.",
		},
		{
			name:    "a timestamp in UTC",
			message: "lease expired at 2026-12-07T04:16:34Z on the coordinator",
			want:    "lease expired at <time> on the coordinator",
		},
		{
			name:    "a timestamp with a fraction and a zone",
			message: "started 2026-12-07 04:16:34.123+01:00, finished 2026-12-07 04:16:35.001+01:00",
			want:    "started <time>, finished <time>",
		},
		{
			name:    "a date or a time of day alone",
			message: "nightly of 2026-12-07 stopped at 04:16:34",
			want:    "nightly of <time> stopped at <time>",
		},
		{
			name:    "a negative number and a fraction",
			message: "offset -42, ratio 3.14",
			want:    "offset -<n>, ratio <n>",
		},
		{
			name:    "sized Verilog literals",
			message: "assertion failed: expected 32'hdead_beef, got 32'h0000_0000",
			want:    "assertion failed: expected <n>, got <n>",
		},
		{
			name:    "runs of spaces and tabs",
			message: "  too   many \t spaces  ",
			want:    "too many spaces",
		},
		{
			name:    "nothing to replace",
			message: "%Error: [soc_tb] reference model rejected the program",
			want:    "%Error: [soc_tb] reference model rejected the program",
		},
		{
			name:    "the empty message",
			message: "",
			want:    "",
		},
	}
	for _, testCase := range cases {
		if got := Normalize(testCase.message); got != testCase.want {
			t.Errorf("%s:\n  message %q\n  got     %q\n  want    %q", testCase.name, testCase.message, got, testCase.want)
		}
	}
}

// Words that happen to consist of hex letters, and short letter-digit mixes,
// are not identifiers.
func TestNormalizeLeavesOrdinaryWordsAlone(t *testing.T) {
	for _, message := range []string{
		"bad cafe faded deadbeef", // letters only: words, whatever they spell
		"stage f1 of the decoder", // too short to be an identifier
		"sha256_tb rv32i uart0",   // digits inside names
		"IRQ_STATUS.DONE",         // dots and underscores inside names
	} {
		if got := Normalize(message); got != message {
			t.Errorf("Normalize(%q) = %q, want it unchanged", message, got)
		}
	}
}

func TestNormalizeRecognisesLongHexIdentifiers(t *testing.T) {
	cases := map[string]string{
		"worker e99480c91cbc died":                 "worker <hex> died",
		"stimulus checksum a69e7b353726c5a2":       "stimulus checksum <hex>",
		"model 12023d752d2b5ddf is missing":        "model <hex> is missing",
		"digest " + strings.Repeat("ab12", 16):     "digest <hex>",
		"upper case 0XDEADBEEF and DEADBEEF01":     "upper case <hex> and <hex>",
		"too short to be an id: ab12, but 0x12 is": "too short to be an id: ab12, but <hex> is",
	}
	for message, want := range cases {
		if got := Normalize(message); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", message, got, want)
		}
	}
}

// Normalizing an already normalized message must change nothing, so the
// placeholders themselves are stable.
func TestNormalizeIsIdempotent(t *testing.T) {
	messages := []string{
		"%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000",
		"started 2026-12-07 04:16:34.123+01:00 in /work/tb/soc/main.cpp:12",
		"worker e99480c91cbc gave up after 0.412s and 3 attempts",
	}
	for _, message := range messages {
		once := Normalize(message)
		if twice := Normalize(once); twice != once {
			t.Errorf("Normalize is not idempotent for %q:\n  once  %q\n  twice %q", message, once, twice)
		}
	}
}

// The purpose of it all: the same cause gives the same signature, whatever
// the cycle, the address, the seed or the worker.
func TestSameCauseGivesTheSameSignature(t *testing.T) {
	groups := []struct {
		kind     string
		messages []string
	}{
		{harness.FaultCPUTrap, []string{
			"%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000 (illegal instruction or misaligned access)",
			"%Error: [soc_tb] CPU trap at cycle 34922 pc=0x00001098 insn=0x00000000 (illegal instruction or misaligned access)",
			"%Error: [soc_tb] CPU trap at cycle 9 pc=0x00000ffc insn=0xdeadbeef (illegal instruction or misaligned access)",
		}},
		{harness.FaultWatchdogTimeout, []string{
			"%Error: [soc_tb] watchdog: no halt after 338090 cycles, last pc=0x00001098 loops_left=59",
			"%Error: [soc_tb] watchdog: no halt after 1201000 cycles, last pc=0x00001004 loops_left=3",
		}},
		{harness.FaultWatchdogTimeout, []string{
			"%Error: [sha256_tb] timeout: IRQ_STATUS.DONE not set 200 cycles after START (message 258, block 0 of 1, cycle 52569)",
			"%Error: [sha256_tb] timeout: IRQ_STATUS.DONE not set 200 cycles after START (message 3, block 14 of 16, cycle 901)",
		}},
		{harness.FaultScoreboardMismatch, []string{
			"%Error: [sha256_tb] digest mismatch for message 1585 (25 bytes, 1 blocks) at cycle 152260",
			"%Error: [sha256_tb] digest mismatch for message 2 (1023 bytes, 16 blocks) at cycle 3001",
		}},
		{harness.FailureSimCrash, []string{
			"%Error: [harness] simulator terminated by signal: killed, after 0.008s",
			"%Error: [harness] simulator terminated by signal: killed, after 1.204s",
		}},
		{"worker_lost", []string{
			"%Error: [coordinator] no result after 3 attempts; every worker that took the job stopped responding, the last one was 4124af43388d",
			"%Error: [coordinator] no result after 3 attempts; every worker that took the job stopped responding, the last one was e99480c91cbc",
		}},
		{harness.FailureBuildFailed, []string{
			"%Error: [harness] model build failed for testbench sha256 after 2 compile runs: %Error: /work/dut/rv-secure-boot-soc/rtl/sha256_accel.v:57:1: syntax error, unexpected endmodule",
			"%Error: [harness] model build failed for testbench sha256 after 2 compile runs: %Error: /home/someone/tidepool/dut/rv-secure-boot-soc/rtl/sha256_accel.v:57:1: syntax error, unexpected endmodule",
		}},
	}

	// Every message of a group has the group's signature, and no two groups
	// share one.
	groupOf := make(map[string]int)
	for index, group := range groups {
		signature := Signature(group.kind, group.messages[0])
		for _, message := range group.messages {
			if got := Signature(group.kind, message); got != signature {
				t.Errorf("group %d: %q has signature %s, the first message of the group has %s",
					index, message, got, signature)
			}
		}
		if other, taken := groupOf[signature]; taken {
			t.Errorf("groups %d and %d are different causes but share signature %s", other, index, signature)
		}
		groupOf[signature] = index
	}
}

// Messages that differ in their words are different causes.
func TestDifferentCausesGiveDifferentSignatures(t *testing.T) {
	const kind = harness.FaultScoreboardMismatch
	messages := []string{
		"%Error: [soc_tb] scoreboard: 1 register and 0 scratch memory mismatches at cycle 7001212",
		"%Error: [sha256_tb] digest mismatch for message 1585 (25 bytes, 1 blocks) at cycle 152260",
		"%Error: [sha256_tb] STATUS mismatch after message 12 at cycle 4000: expected 0x00000001 actual 0x00000000",
	}
	seen := make(map[string]string)
	for _, message := range messages {
		signature := Signature(kind, message)
		if other, duplicate := seen[signature]; duplicate {
			t.Errorf("%q and %q share signature %s", other, message, signature)
		}
		seen[signature] = message
	}
}

// Two failure kinds never share a signature, even with identical text.
func TestFailureKindIsPartOfTheSignature(t *testing.T) {
	const message = "%Error: something went wrong at cycle 5"
	if Signature(harness.FaultCPUTrap, message) == Signature(harness.FaultWatchdogTimeout, message) {
		t.Error("two failure kinds with the same message share a signature")
	}
}

func TestSignatureLooksLikeAnIdentifier(t *testing.T) {
	signature := Signature(harness.FaultCPUTrap, "%Error: [soc_tb] CPU trap at cycle 16878")
	if len(signature) != 16 || strings.ToLower(signature) != signature {
		t.Errorf("signature %q is not 16 lower-case hex digits", signature)
	}
	for _, character := range signature {
		isHex := (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')
		if !isHex {
			t.Errorf("signature %q contains %q", signature, character)
		}
	}
}

// The signature of one fixed failure is written down here. If this test
// fails, the normalization rules or the hashing changed, and every stored
// signature now means something else: change signatureVersion along with
// this value.
func TestSignatureFormatIsPinned(t *testing.T) {
	const want = "dea5e0c3ca848178"
	got := Signature(harness.FaultCPUTrap,
		"%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000 (illegal instruction or misaligned access)")
	if got != want {
		t.Errorf("signature of the reference failure is %s, want %s", got, want)
	}
}
