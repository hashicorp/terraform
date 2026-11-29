// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package arguments

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestParseConvert(t *testing.T) {
	t.Parallel()

	testCases := map[string]struct {
		args      []string
		want      *Convert
		wantError bool
	}{
		"json filename": {
			args: []string{"-json=filename.json"},
			want: &Convert{
				JSONPath:     "filename.json",
				InputEnabled: true,
			},
		},
		"json filename with separate flag value": {
			args: []string{"-json", "dir/values.json"},
			want: &Convert{
				JSONPath:     "dir/values.json",
				InputEnabled: true,
			},
		},
		"input disabled": {
			args: []string{"-json=filename.json", "-input=false"},
			want: &Convert{
				JSONPath:     "filename.json",
				InputEnabled: false,
			},
		},
		"missing filename": {
			args:      []string{},
			want:      &Convert{InputEnabled: true},
			wantError: true,
		},
		"positional argument": {
			args:      []string{"-json=filename.json", "extra"},
			want:      &Convert{JSONPath: "filename.json", InputEnabled: true},
			wantError: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, diags := ParseConvert(tc.args)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("wrong result\n%s", diff)
			}
			if tc.wantError && !diags.HasErrors() {
				t.Fatal("expected an error diagnostic")
			}
			if !tc.wantError && diags.HasErrors() {
				t.Fatalf("unexpected diagnostics: %s", diags.Err())
			}
		})
	}
}
