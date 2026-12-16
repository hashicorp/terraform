// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terminal

import "testing"

func TestEscapeControls(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"empty", "", ""},
		{"printable", `café 東京 "a\b"`, `café 東京 "a\b"`},
		{"C0 and DEL", "\x00\a\b\t\n\v\f\r\x1b\x1f\x7f", `\x00\a\b\t\n\v\f\r\x1b\x1f\x7f`},
		{"C1", "\u0080\u0085\u009b\u009f", `\u0080\u0085\u009b\u009f`},
		{"line separators", "café\u2028東京\u2029end", `café\u2028東京\u2029end`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := EscapeControls(tc.input); got != tc.want {
				t.Errorf("EscapeControls(%q) = %q; want %q", tc.input, got, tc.want)
			}
		})
	}
}

func BenchmarkEscapeControls(b *testing.B) {
	for _, tc := range []struct{ name, input string }{
		{"ASCII", "resource-east-001"},
		{"Unicode", "resource-café-東京"},
		{"Controls", "resource\n\r\x1b\u2028"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				EscapeControls(tc.input)
			}
		})
	}
}
