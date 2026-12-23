// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"fmt"

	"github.com/hashicorp/terraform/internal/command/arguments"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacksce"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// "terraform apply/destroy" for a stack configuration.
func (m *Meta) stacksCEApply(args *arguments.Apply, destroy bool) int {
	view := newStacksCEView(m, args.ViewType == arguments.ViewJSON, args.InputEnabled)
	diags := stacksCEUnsupported(args.Operation, args.State, args.PolicyPaths, "")
	if diags.HasErrors() {
		view.Diagnostics(diags)
		return 1
	}

	var saved *stacksce.SavedPlan
	if args.PlanPath != "" {
		if !stacksce.IsSavedStackPlan(args.PlanPath) {
			view.Diagnostics(diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Not a stack plan file",
				fmt.Sprintf("The file %s was not created by \"terraform plan -out\" for a stack configuration.", args.PlanPath),
			)))
			return 1
		}
		var err error
		saved, err = stacksce.ReadSavedPlan(args.PlanPath)
		if err != nil {
			view.Diagnostics(diags.Append(fmt.Errorf("failed to read plan file: %w", err)))
			return 1
		}
	}

	rawVars, moreDiags := args.Vars.CollectValues(func(string, []byte) {})
	diags = diags.Append(moreDiags)
	view.Diagnostics(diags)
	if diags.HasErrors() {
		return 1
	}

	ctx := m.CommandContext()
	runner, cleanup, diags := m.stacksCERunner(ctx, view, rawVars)
	view.Diagnostics(diags)
	if diags.HasErrors() {
		return 1
	}
	defer cleanup()

	runner.AutoApprove = args.AutoApprove
	runner.Mode = stacksCEPlanMode(args.Operation.PlanMode)
	if destroy {
		runner.Mode = stacks.PlanMode_DESTROY
	}

	ctx, stopWatching := m.stacksCEHandleInterrupts(ctx, view, runner)
	defer stopWatching()

	if saved != nil {
		diags = runner.ApplySaved(ctx, saved)
	} else {
		diags = runner.ApplyAll(ctx)
	}
	view.Diagnostics(diags)
	view.ApplySummary()
	if diags.HasErrors() || view.anyFailed() || runner.Stopped() {
		return 1
	}
	return 0
}
