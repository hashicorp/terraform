// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terminal

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// EscapeControls makes control characters and Unicode line and paragraph
// separators visible in a UTF-8 field intended for single-line human output.
// Apply it to individual fields, not to complete messages that may contain
// intentional formatting.
func EscapeControls(s string) string {
	var out strings.Builder
	var quoted [8]byte // A quoted \uNNNN escape is eight bytes.
	start := 0
	for i, r := range s {
		if !unicode.IsControl(r) && r != '\u2028' && r != '\u2029' {
			continue
		}
		if start == 0 {
			out.Grow(len(s))
		}
		out.WriteString(s[start:i])
		escaped := strconv.AppendQuoteRune(quoted[:0], r)
		out.Write(escaped[1 : len(escaped)-1]) // Omit the surrounding quotes.
		start = i + utf8.RuneLen(r)
	}
	if start == 0 {
		return s
	}
	out.WriteString(s[start:])
	return out.String()
}
