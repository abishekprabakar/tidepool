package harness

import (
	"strconv"
	"strings"
)

// errorPrefix starts every failure line in a log. Verilator uses it for its
// own run-time errors and the testbenches and the harness follow suit, so one
// rule finds the failure message whatever produced it.
const errorPrefix = "%Error"

// resultPrefix starts the machine-readable summary a testbench prints as its
// last line, for example:
//
//	TB_RESULT status=fail cycles=1508386 instructions=1375847 reason=cpu_trap
const resultPrefix = "TB_RESULT "

// tbSummary is the parsed TB_RESULT line.
type tbSummary struct {
	Found  bool
	Status string
	Cycles uint64
	Reason string
}

// parseTBResult finds the last TB_RESULT line in a log and parses its
// key=value fields. Unknown keys are ignored.
func parseTBResult(log string) tbSummary {
	var summary tbSummary
	for _, line := range strings.Split(log, "\n") {
		if !strings.HasPrefix(line, resultPrefix) {
			continue
		}
		summary = tbSummary{Found: true}
		for _, field := range strings.Fields(line[len(resultPrefix):]) {
			key, value, hasValue := strings.Cut(field, "=")
			if !hasValue {
				continue
			}
			switch key {
			case "status":
				summary.Status = value
			case "cycles":
				cycles, err := strconv.ParseUint(value, 10, 64)
				if err == nil {
					summary.Cycles = cycles
				}
			case "reason":
				summary.Reason = value
			}
		}
	}
	return summary
}

// firstErrorLine returns the first line of a log that starts with "%Error",
// or an empty string if there is none.
func firstErrorLine(log string) string {
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, errorPrefix) {
			return strings.TrimRight(line, "\r")
		}
	}
	return ""
}
