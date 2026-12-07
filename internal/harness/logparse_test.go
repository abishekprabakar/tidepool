package harness

import "testing"

func TestParseTBResult(t *testing.T) {
	log := `[soc_tb] test=rand_mix seed=5 cycle_budget=7000000
%Error: [soc_tb] CPU trap at cycle 1508386 pc=0x00001098 insn=0x00000000 (illegal instruction or misaligned access)
[soc_tb] FAIL
TB_RESULT status=fail cycles=1508386 instructions=1375847 reason=cpu_trap
`
	summary := parseTBResult(log)
	if !summary.Found {
		t.Fatal("TB_RESULT line was not found")
	}
	if summary.Status != "fail" || summary.Cycles != 1508386 || summary.Reason != "cpu_trap" {
		t.Errorf("parsed wrongly: %+v", summary)
	}
}

func TestParseTBResultPass(t *testing.T) {
	summary := parseTBResult("[sha256_tb] PASS\nTB_RESULT status=pass cycles=11000068 messages=114584\n")
	if !summary.Found || summary.Status != "pass" || summary.Cycles != 11000068 || summary.Reason != "" {
		t.Errorf("parsed wrongly: %+v", summary)
	}
}

// A log that stops before the summary, as after a crash, has no result.
func TestParseTBResultMissing(t *testing.T) {
	summary := parseTBResult("[soc_tb] test=rand_mix seed=5\n[soc_tb] reset released at cycle 10\n")
	if summary.Found {
		t.Errorf("found a result in a log without one: %+v", summary)
	}
}

// The prefix must be at the start of a line. Text that merely mentions
// TB_RESULT is not a result.
func TestParseTBResultOnlyAtLineStart(t *testing.T) {
	summary := parseTBResult("note: TB_RESULT status=pass cycles=1\n")
	if summary.Found {
		t.Errorf("accepted a TB_RESULT that is not at the start of a line: %+v", summary)
	}
}

func TestFirstErrorLine(t *testing.T) {
	log := `[soc_tb] halt at cycle 7157356 (5.20 cycles per instruction)
%Error: [soc_tb] scoreboard: 0 register and 1 scratch memory mismatches at cycle 7157356
%Error: [soc_tb]   mem[0x10000b9c] expected 0x71befbc3 actual 0x71befbc1
[soc_tb] FAIL
`
	want := "%Error: [soc_tb] scoreboard: 0 register and 1 scratch memory mismatches at cycle 7157356"
	got := firstErrorLine(log)
	if got != want {
		t.Errorf("firstErrorLine:\n got  %q\n want %q", got, want)
	}

	if line := firstErrorLine("[soc_tb] PASS\n"); line != "" {
		t.Errorf("found an error line in a clean log: %q", line)
	}
}
