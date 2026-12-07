package harness

import (
	"strings"
	"testing"
)

// A log is whatever a simulator printed, and a simulator that has gone wrong
// prints anything. Reading a log must not crash and must not read a verdict
// into a line that does not give one.
//
// "go test" runs the examples below. To let Go search for more:
//
//	go test ./internal/harness -run '^$' -fuzz FuzzReadLog -fuzztime 30s
func FuzzReadLog(f *testing.F) {
	examples := []string{
		"",
		"[soc_tb] PASS\nTB_RESULT status=pass cycles=196860 instructions=42625\n",
		"%Error: [soc_tb] CPU trap at cycle 16878\n[soc_tb] FAIL\nTB_RESULT status=fail cycles=16878 reason=cpu_trap\n",
		"TB_RESULT ",
		"TB_RESULT status",
		"TB_RESULT status= cycles=-1 reason=",
		"TB_RESULT cycles=99999999999999999999999999 status=pass",
		"TB_RESULT status=pass\nTB_RESULT status=fail reason=late\n",
		" TB_RESULT status=pass\n",
		"%Error\r\n%Error: second\r\n",
		"[harness] started\n%Error: [harness] wall-clock limit of 1s exceeded, simulator killed\n",
		"\x00\x01\x02TB_RESULT status=pass\x00",
		strings.Repeat("TB_RESULT status=pass cycles=1\n", 200),
	}
	for _, example := range examples {
		f.Add(example)
	}
	f.Fuzz(func(t *testing.T, log string) {
		summary := parseTBResult(log)
		// A verdict is only ever read from a line that starts with the
		// marker.
		hasResultLine := strings.HasPrefix(log, resultPrefix) || strings.Contains(log, "\n"+resultPrefix)
		if summary.Found != hasResultLine {
			t.Errorf("parseTBResult found=%v, but a line starting with %q is present=%v\nlog: %q",
				summary.Found, resultPrefix, hasResultLine, log)
		}
		if !summary.Found && (summary.Status != "" || summary.Cycles != 0 || summary.Reason != "") {
			t.Errorf("parseTBResult gave values without a result line: %+v", summary)
		}

		message := firstErrorLine(log)
		if message != "" {
			if !strings.HasPrefix(message, errorPrefix) {
				t.Errorf("firstErrorLine = %q, which is not an error line", message)
			}
			if strings.Contains(message, "\n") {
				t.Errorf("firstErrorLine = %q spans more than one line", message)
			}
			if !strings.Contains(log, message) {
				t.Errorf("firstErrorLine = %q is not in the log", message)
			}
		}

		if first, second := hashTestbenchOutput(log), hashTestbenchOutput(log); first != second {
			t.Errorf("hashTestbenchOutput gave two answers for one log: %s and %s", first, second)
		}
	})
}
