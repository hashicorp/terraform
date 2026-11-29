// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package views

import (
	"fmt"

	"github.com/hashicorp/terraform/internal/tfdiags"
)

// Convert is the view for the `terraform convert` command.
type Convert interface {
	// Wrote reports that HCL was written to path. replaced is true when an
	// existing file was overwritten after the user confirmed it.
	Wrote(path string, replaced bool)

	Diagnostics(diags tfdiags.Diagnostics)
}

// NewConvert returns the human view for `terraform convert`.
func NewConvert(view *View) Convert {
	return &ConvertHuman{view: view}
}

// ConvertHuman renders convert results as plain text.
type ConvertHuman struct {
	view *View
}

var _ Convert = (*ConvertHuman)(nil)

func (v *ConvertHuman) Wrote(path string, replaced bool) {
	verb := "Wrote"
	if replaced {
		verb = "Overwrote"
	}
	v.view.streams.Println(fmt.Sprintf("%s %s", verb, path))
}

func (v *ConvertHuman) Diagnostics(diags tfdiags.Diagnostics) {
	v.view.Diagnostics(diags)
}
