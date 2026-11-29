// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package arguments

import (
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// Convert represents the command-line arguments for the convert command.
type Convert struct {
	// JSONPath is the path to the JSON file to convert, from -json=<filename>.
	JSONPath string

	// InputEnabled is false when the user passed -input=false. An existing
	// output file is left unchanged in that case, because Terraform cannot
	// ask for confirmation.
	InputEnabled bool
}

// ParseConvert processes CLI arguments for `terraform convert`.
func ParseConvert(args []string) (*Convert, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	conv := &Convert{
		InputEnabled: true,
	}

	cmdFlags := defaultFlagSet("convert")
	cmdFlags.StringVar(&conv.JSONPath, "json", "", "json")
	cmdFlags.BoolVar(&conv.InputEnabled, "input", true, "input")

	if err := cmdFlags.Parse(args); err != nil {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Failed to parse command-line flags",
			err.Error(),
		))
		return conv, diags
	}

	if conv.JSONPath == "" {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Missing JSON filename",
			"The -json flag is required and must name the JSON file to convert, for example: terraform convert -json=filename.json",
		))
	}

	if len(cmdFlags.Args()) > 0 {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Too many command line arguments",
			"Expected no positional arguments. Pass the JSON file with -json=filename.json.",
		))
	}

	return conv, diags
}
