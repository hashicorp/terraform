// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terminal

import "testing"

func TestEscapeControls(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"empty", "", ""},
		{"literal quotes and backslash", `"a\b"`, `"a\b"`},
		{"printable Japanese", "東京", "東京"},
		{"printable accented Latin", "café", "café"},
		{"printable punctuation", "owner’s backup", "owner’s backup"},
		{"newline", "east\nwest", `east\nwest`},
		{"carriage return", "east\rwest", `east\rwest`},
		{"tab", "east\twest", `east\twest`},
		{"escape", "\x1b", `\x1b`},
		{"bell", "\a", `\a`},
		{"backspace", "\b", `\b`},
		{"other C0 controls and DEL", "\x00\v\f\x1f\x7f", `\x00\v\f\x1f\x7f`},
		{"C1 controls", "\u0080\u0085\u009b\u009f", `\u0080\u0085\u009b\u009f`},
		{"Unicode line separator", "east\u2028west", `east\u2028west`},
		{"Unicode paragraph separator", "east\u2029west", `east\u2029west`},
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
