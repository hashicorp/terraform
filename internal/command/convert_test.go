// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestJSONToHCL(t *testing.T) {
	t.Parallel()

	testCases := map[string]struct {
		src       string
		want      string
		wantError bool
	}{
		"object": {
			src: `{"region":"us-west-2","count":2,"enabled":true}`,
			want: `count   = 2
enabled = true
region  = "us-west-2"
`,
		},
		"nested object and list": {
			src: `{"cidrs":["10.0.0.0/16","10.1.0.0/16"],"tags":{"Name":"web","Env":"dev"}}`,
			want: `cidrs = ["10.0.0.0/16", "10.1.0.0/16"]
tags = {
  Env  = "dev"
  Name = "web"
}
`,
		},
		"null attribute": {
			src:  `{"optional":null}`,
			want: "optional = null\n",
		},
		"empty object": {
			src:  `{}`,
			want: "",
		},
		"invalid json": {
			src:       `{`,
			wantError: true,
		},
		"array root": {
			src:       `[1, 2]`,
			wantError: true,
		},
		"invalid identifier": {
			src:       `{"not valid": 1}`,
			wantError: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, diags := jsonToHCL([]byte(tc.src))
			if tc.wantError {
				if !diags.HasErrors() {
					t.Fatal("expected an error diagnostic")
				}
				return
			}
			if diags.HasErrors() {
				t.Fatalf("unexpected diagnostics: %s", diags.Err())
			}
			if diff := cmp.Diff(tc.want, string(got)); diff != "" {
				t.Errorf("wrong result\n%s", diff)
			}
		})
	}
}

func TestConvert_writesTfvars(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "filename.json")
	if err := os.WriteFile(jsonPath, []byte(`{"region":"us-west-2","count":1}`), 0600); err != nil {
		t.Fatal(err)
	}

	view, done := testView(t)
	c := &ConvertCommand{
		Meta: Meta{View: view},
	}
	if code := c.Run([]string{"-json=" + jsonPath}); code != 0 {
		t.Fatalf("convert command was unsuccessful:\n%s", done(t).Stderr())
	}
	output := done(t)

	outPath := filepath.Join(dir, "filename.tfvars")
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	want := `count  = 1
region = "us-west-2"
`
	if diff := cmp.Diff(want, string(got)); diff != "" {
		t.Errorf("wrong tfvars\n%s", diff)
	}
	if diff := cmp.Diff("Wrote "+outPath+"\n", output.Stdout()); diff != "" {
		t.Errorf("wrong stdout\n%s", diff)
	}
}

func TestConvert_promptsBeforeOverwrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "filename.json")
	outPath := filepath.Join(dir, "filename.tfvars")
	original := []byte("region = \"keep-me\"\n")
	if err := os.WriteFile(jsonPath, []byte(`{"region":"us-west-2"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, original, 0600); err != nil {
		t.Fatal(err)
	}

	t.Run("no leaves the file unchanged", func(t *testing.T) {
		uiInput, _ := testInputMap(t, map[string]string{
			"convert-overwrite-tfvars": "no",
		})
		view, done := testView(t)
		c := &ConvertCommand{
			Meta: Meta{
				View: view,
				testingOverrides: &testingOverrides{
					UIInput: uiInput,
				},
			},
		}
		code := c.Run([]string{"-json=" + jsonPath})
		output := done(t)
		if code == 0 {
			t.Fatalf("expected a non-zero exit when overwrite is declined\nstdout: %s\nstderr: %s", output.Stdout(), output.Stderr())
		}
		got, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(string(original), string(got)); diff != "" {
			t.Errorf("existing file was changed\n%s", diff)
		}
	})

	t.Run("yes replaces the file", func(t *testing.T) {
		uiInput, _ := testInputMap(t, map[string]string{
			"convert-overwrite-tfvars": "yes",
		})
		view, done := testView(t)
		c := &ConvertCommand{
			Meta: Meta{
				View: view,
				testingOverrides: &testingOverrides{
					UIInput: uiInput,
				},
			},
		}
		if code := c.Run([]string{"--json=" + jsonPath}); code != 0 {
			t.Fatalf("convert command was unsuccessful:\n%s", done(t).Stderr())
		}
		got, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		want := "region = \"us-west-2\"\n"
		if diff := cmp.Diff(want, string(got)); diff != "" {
			t.Errorf("wrong tfvars\n%s", diff)
		}
	})
}

func TestConvert_inputFalseDoesNotOverwrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "filename.json")
	outPath := filepath.Join(dir, "filename.tfvars")
	original := []byte("region = \"keep-me\"\n")
	if err := os.WriteFile(jsonPath, []byte(`{"region":"us-west-2"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, original, 0600); err != nil {
		t.Fatal(err)
	}

	view, done := testView(t)
	c := &ConvertCommand{
		Meta: Meta{View: view},
	}
	if code := c.Run([]string{"-json=" + jsonPath, "-input=false"}); code == 0 {
		t.Fatal("expected a non-zero exit when input is disabled and the output exists")
	}
	_ = done(t)

	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(string(original), string(got)); diff != "" {
		t.Errorf("existing file was changed\n%s", diff)
	}
}
