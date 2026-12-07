// Package triage groups failures by cause.
//
// Two failures with the same cause rarely print the same message: the cycle
// number differs, or the address, the seed, the time of day, the worker's
// directory. Normalize removes those variable parts, and Signature hashes
// what is left, so that failures can be grouped by signature.
package triage

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Placeholders that replace the variable parts of a message.
const (
	placeholderTime   = "<time>"
	placeholderPath   = "<path>"
	placeholderHex    = "<hex>"
	placeholderNumber = "<n>"
)

// signatureVersion is hashed into every signature. If the normalization
// rules change, changing this string keeps old and new signatures apart.
const signatureVersion = "tidepool-signature-v1"

// signatureLength is the number of hex digits of a signature. Sixteen digits
// are 64 bits, far more than needed to tell apart the few hundred distinct
// failure causes a project has, and short enough to read and to type.
const signatureLength = 16

// minBareHexLength is how long a run of hex digits without a "0x" prefix has
// to be before it is treated as an identifier such as a container id or a
// hash. Shorter runs are too likely to be ordinary words like "bad" or "f1".
const minBareHexLength = 8

// Normalize rewrites a failure message so that two failures with the same
// cause give the same text. It replaces timestamps, file paths, hexadecimal
// values and numbers with placeholders and collapses runs of spaces.
//
// A variable part is only recognised where a word starts. Digits inside a
// name are part of the name: "sha256_tb" and "x12" are left alone, because
// there the digits say which testbench or which register, not how often or
// how far.
func Normalize(message string) string {
	var out strings.Builder
	position := 0
	for position < len(message) {
		wordStart := position == 0 || !isWordByte(message[position-1])
		if wordStart {
			rest := message[position:]
			if length := timestampLength(rest); length > 0 {
				out.WriteString(placeholderTime)
				position += length
				continue
			}
			if length := pathLength(rest); length > 0 {
				out.WriteString(placeholderPath)
				position += length
				continue
			}
			if length := hexLength(rest); length > 0 {
				out.WriteString(placeholderHex)
				position += length
				continue
			}
			if length := numberLength(rest); length > 0 {
				out.WriteString(placeholderNumber)
				position += length
				continue
			}
		}
		out.WriteByte(message[position])
		position++
	}
	return collapseSpaces(out.String())
}

// Signature returns the identifier of a failure cause: a hash of the failure
// kind and the normalized message.
//
// The kind is included so that two different kinds of failure never share a
// signature, even if their messages normalize to the same text.
func Signature(failureKind string, message string) string {
	hasher := sha256.New()
	hasher.Write([]byte(signatureVersion))
	hasher.Write([]byte{'\n'})
	hasher.Write([]byte(failureKind))
	hasher.Write([]byte{'\n'})
	hasher.Write([]byte(Normalize(message)))
	return hex.EncodeToString(hasher.Sum(nil))[:signatureLength]
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isHexDigit(b byte) bool {
	return isDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// isWordByte reports whether b can be part of a name or a number.
func isWordByte(b byte) bool {
	return isLetter(b) || isDigit(b) || b == '_'
}

// endsWord reports whether a token of the given length ends where a word
// ends, that is, the next byte is not part of a name or number.
func endsWord(text string, length int) bool {
	return length == len(text) || !isWordByte(text[length])
}

// digitsLength returns how many digits text starts with.
func digitsLength(text string) int {
	length := 0
	for length < len(text) && isDigit(text[length]) {
		length++
	}
	return length
}

// timestampLength returns the length of the date, time of day, or date and
// time that text starts with, or 0. Examples:
//
//	2026-12-07T04:16:34Z
//	2026-12-07 04:16:34.123+01:00
//	2026-12-07
//	04:16:34
func timestampLength(text string) int {
	length := dateLength(text)
	if length > 0 {
		// A time of day may follow, after "T" or one space.
		if length < len(text) && (text[length] == 'T' || text[length] == ' ') {
			if clock := clockLength(text[length+1:]); clock > 0 {
				length += 1 + clock
			}
		}
	} else {
		length = clockLength(text)
	}
	if length == 0 || !endsWord(text, length) {
		return 0
	}
	return length
}

// dateLength matches YYYY-MM-DD.
func dateLength(text string) int {
	const length = len("2026-12-07")
	if len(text) < length {
		return 0
	}
	for index := 0; index < length; index++ {
		isDash := index == 4 || index == 7
		if isDash && text[index] != '-' {
			return 0
		}
		if !isDash && !isDigit(text[index]) {
			return 0
		}
	}
	return length
}

// clockLength matches HH:MM:SS, optionally followed by a fraction of a second
// and a time zone ("Z", "+01:00" or "-0800").
func clockLength(text string) int {
	const base = len("04:16:34")
	if len(text) < base {
		return 0
	}
	for index := 0; index < base; index++ {
		isColon := index == 2 || index == 5
		if isColon && text[index] != ':' {
			return 0
		}
		if !isColon && !isDigit(text[index]) {
			return 0
		}
	}
	length := base

	// Fraction of a second.
	if length+1 < len(text) && text[length] == '.' && isDigit(text[length+1]) {
		length += 1 + digitsLength(text[length+1:])
	}
	// Time zone.
	if length < len(text) && text[length] == 'Z' {
		return length + 1
	}
	if length < len(text) && (text[length] == '+' || text[length] == '-') {
		zone := text[length+1:]
		if len(zone) >= 5 && digitsLength(zone) == 2 && zone[2] == ':' && digitsLength(zone[3:]) >= 2 {
			return length + 1 + 5
		}
		if digitsLength(zone) == 4 {
			return length + 1 + 4
		}
	}
	return length
}

// isPathByte reports whether b can appear in a file path.
func isPathByte(b byte) bool {
	return isWordByte(b) || b == '/' || b == '.' || b == '-' || b == '+'
}

// pathLength returns the length of the file path that text starts with, or
// 0. A path is a run of path characters that contains a slash and at least
// one letter or digit, such as:
//
//	/work/dut/rv-secure-boot-soc/rtl/uart.v
//	../tb/common/prng.h
//	build/models/soc-12023d752d2b5ddf/Vsoc_top
//
// A trailing full stop is taken to end the sentence, not the path.
func pathLength(text string) int {
	length := 0
	hasSlash := false
	hasLetterOrDigit := false
	for length < len(text) && isPathByte(text[length]) {
		if text[length] == '/' {
			hasSlash = true
		}
		if isLetter(text[length]) || isDigit(text[length]) {
			hasLetterOrDigit = true
		}
		length++
	}
	if !hasSlash || !hasLetterOrDigit {
		return 0
	}
	for length > 0 && text[length-1] == '.' {
		length--
	}
	return length
}

// hexLength returns the length of the hexadecimal value that text starts
// with, or 0. It accepts values with a "0x" prefix of any length, and values
// without a prefix that are long enough to be an identifier and contain both
// a digit and a letter:
//
//	0x00001098
//	4124af43388d
//	a69e7b353726c5a2
//
// A run of digits alone is a number, and a run of letters alone is a word.
func hexLength(text string) int {
	if len(text) > 2 && text[0] == '0' && (text[1] == 'x' || text[1] == 'X') {
		length := 2
		for length < len(text) && isHexDigit(text[length]) {
			length++
		}
		if length > 2 && endsWord(text, length) {
			return length
		}
		return 0
	}

	length := 0
	hasDigit := false
	hasLetter := false
	for length < len(text) && isHexDigit(text[length]) {
		if isDigit(text[length]) {
			hasDigit = true
		} else {
			hasLetter = true
		}
		length++
	}
	if length >= minBareHexLength && hasDigit && hasLetter && endsWord(text, length) {
		return length
	}
	return 0
}

// numberLength returns the length of the number that text starts with, or 0.
// It accepts whole numbers, decimal fractions and Verilog-style sized
// literals:
//
//	152260
//	0.412      (the "s" of "0.412s" is left in place)
//	32'hdead_beef
//
// A number may be followed directly by a unit, so unlike the other tokens it
// does not have to end at a word boundary.
func numberLength(text string) int {
	length := digitsLength(text)
	if length == 0 {
		return 0
	}
	// Decimal fraction.
	if length+1 < len(text) && text[length] == '.' && isDigit(text[length+1]) {
		length += 1 + digitsLength(text[length+1:])
	}
	// Verilog literal: a tick, a base letter, then digits.
	if length+2 < len(text) && text[length] == '\'' && isVerilogBase(text[length+1]) && isVerilogDigit(text[length+2]) {
		length += 2
		for length < len(text) && isVerilogDigit(text[length]) {
			length++
		}
	}
	return length
}

func isVerilogBase(b byte) bool {
	switch b {
	case 'h', 'H', 'd', 'D', 'b', 'B', 'o', 'O':
		return true
	default:
		return false
	}
}

// isVerilogDigit accepts hex digits, the digit separator "_" and the
// unknown and high-impedance markers x and z.
func isVerilogDigit(b byte) bool {
	return isHexDigit(b) || b == '_' || b == 'x' || b == 'X' || b == 'z' || b == 'Z'
}

// collapseSpaces replaces every run of spaces and tabs with one space and
// removes leading and trailing space.
func collapseSpaces(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
