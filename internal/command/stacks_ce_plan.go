// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"fmt"

	"github.com/hashicorp/terraform/internal/command/arguments"
	"github.com/hashicorp/terraform/internal/stacksce"
	"github.com/hashicorp/terraform/internal/stacksce/stacksce1"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// "terraform plan" for a stack configuration
func (m *Meta) stacksCEPlan(args *arguments.Plan) int {
	view := newStacksCEView(m, args.ViewType == arguments.ViewJSON, args.InputEnabled)
	diags := stacksCEUnsupported(args.Operation, args.State, args.PolicyPaths, args.GenerateConfigPath)
	if diags.HasErrors() {
		view.Diagnostics(diags)
		return 1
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
	runner.Mode = stacksCEPlanMode(args.Operation.PlanMode)

	ctx, stopWatching := m.stacksCEHandleInterrupts(ctx, view, runner)
	defer stopWatching()

	results, diags := runner.PlanAll(ctx)
	view.PlanSummary(results)
	if diags.HasErrors() || runner.Stopped() {
		return 1
	}

	if args.OutPath != "" {
		saved := &stacksce.SavedPlan{
			Manifest: stacksce.SavedPlanManifest{FormatVersion: 1},
			Plans:    make(map[string]*stacksce1.StackPlan),
		}
		for _, r := range results {
			checksum, err := stacksce.StateChecksum(r.Deployment)
			if err != nil {
				view.Diagnostics(tfdiags.Diagnostics{}.Append(err))
				return 1
			}
			saved.Manifest.Deployments = append(saved.Manifest.Deployments, stacksce.SavedPlanDeploymentSummary{
				Name:               r.Deployment,
				PriorStateChecksum: checksum,
			})
			saved.Plans[r.Deployment] = r.Plan
		}
		if err := stacksce.WriteSavedPlan(args.OutPath, saved); err != nil {
			view.Diagnostics(tfdiags.Diagnostics{}.Append(fmt.Errorf("failed to write plan file: %w", err)))
			return 1
		}
		view.Message(fmt.Sprintf("\n[reset]Saved the plan to: %s\n\nTo perform exactly these actions, run the following command to apply:\n    terraform apply %q", args.OutPath, args.OutPath))
	}

	if args.DetailedExitCode {
		for _, r := range results {
			if r.Changes.Total > 0 {
				return 2
			}
		}
	}
	return 0
}
