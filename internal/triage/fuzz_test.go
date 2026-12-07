package triage

import (
	"strings"
	"testing"
)

// A failure message is whatever a simulator, a compiler or a testbench
// printed. Normalize has to cope with all of it: it must not crash, must
// give the same answer every time, and must never make a message longer than
// its placeholders can explain.
//
// "go test" runs the examples below. To let Go search for more:
//
//	go test ./internal/triage -run '^$' -fuzz FuzzNormalize -fuzztime 30s
func FuzzNormalize(f *testing.F) {
	examples := []string{
		"",
		"%Error: [soc_tb] CPU trap at cycle 16878 pc=0x00001098 insn=0x00000000",
		"%Error: [sha256_tb] digest mismatch for message 3 (56 bytes) of 8",
		"%Error: tb/soc/main.cpp:214: Assertion failed at 2026-12-07T08:35:24Z",
		"%Error: [harness] simulator terminated by signal: killed, after 0.031s",
		"32'hdeadbeef != 8'b1010_1010 in /work/dut/rtl/uart.v:17",
		"0x", "0x0x0x", "1e309", "12:34:56.789", "2026-13-45T25:61:61Z", "////", "a/b/../c",
		"\x00\xff\xfe", "   \t\t  ", "%Error: é 0x1F 日本語 12",
		strings.Repeat("9", 5000),
		strings.Repeat("/a", 3000),
	}
	for _, example := range examples {
		f.Add(example)
	}
	f.Fuzz(func(t *testing.T, message string) {
		normalized := Normalize(message)
		if again := Normalize(message); again != normalized {
			t.Errorf("Normalize gave two answers for %q: %q and %q", message, normalized, again)
		}
		// Every placeholder replaces at least one byte of the message and
		// is at most six bytes long ("<time>", "<path>").
		if len(normalized) > 6*len(message) {
			t.Errorf("Normalize(%q) grew to %d bytes", message, len(normalized))
		}
		// Collapsing spaces leaves no two in a row and none at the ends.
		if strings.Contains(normalized, "  ") || normalized != strings.TrimSpace(normalized) {
			t.Errorf("Normalize(%q) = %q has spaces left over", message, normalized)
		}

		signature := Signature("some_kind", message)
		if len(signature) != signatureLength {
			t.Errorf("Signature of %q is %q, want %d characters", message, signature, signatureLength)
		}
	})
}
