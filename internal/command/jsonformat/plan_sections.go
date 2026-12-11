// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package jsonformat

import (
	"strings"

	"github.com/hashicorp/terraform/internal/command/format"
	"github.com/hashicorp/terraform/internal/command/jsonformat/computed"
	"github.com/hashicorp/terraform/internal/command/jsonformat/differ"
	"github.com/hashicorp/terraform/internal/command/jsonformat/structured"
	"github.com/hashicorp/terraform/internal/command/jsonformat/structured/attribute_path"
	"github.com/hashicorp/terraform/internal/command/jsonplan"
	"github.com/hashicorp/terraform/internal/command/jsonstate"
	"github.com/hashicorp/terraform/internal/plans"
)

// HumanPlanBody returns the individual changes in the given plan: each
// planned resource change (including any actions its lifecycle triggers),
// each deferred resource change with the reason it was deferred, and each
// directly-invoked action. It omits the headings, symbol legend, summary
// line, and output changes that RenderHumanPlan adds around them.
func (renderer Renderer) HumanPlanBody(plan Plan, mode plans.Mode) string {
	diffs := precomputeDiffs(plan, mode)

	var parts []string
	for _, change := range diffs.changes {
		if !shouldRenderChange(change) {
			continue
		}
		if rendered, ok := renderHumanDiff(renderer, change, proposedChange); ok {
			parts = append(parts, rendered)
		}
	}
	for _, deferred := range diffs.deferred {
		if rendered, ok := renderHumanDeferredDiff(renderer, deferred); ok {
			parts = append(parts, rendered)
		}
	}
	if actions := renderHumanActionInvocations(renderer, diffs.actions); actions != "" {
		parts = append(parts, actions)
	}
	return strings.Join(parts, "\n\n")
}

// RenderHumanActionLegend prints the explanation of the change symbols, as
// at the top of a workspace plan, for the actions in the given resource
// changes.
func (renderer Renderer) RenderHumanActionLegend(changes []jsonplan.ResourceChange) {
	counts := make(map[plans.Action]int)
	for _, change := range changes {
		action := jsonplan.UnmarshalActions(change.Change.Actions)
		if action == plans.NoOp {
			continue
		}
		if action == plans.Delete && change.Mode != jsonstate.ManagedResourceMode {
			continue
		}
		counts[action]++
	}
	if len(counts) == 0 {
		return
	}

	renderer.Streams.Println(format.WordWrap(
		"\nTerraform used the selected providers to generate the following execution plan. Resource actions are indicated with the following symbols:",
		renderer.Streams.Stdout.Columns()))
	for _, action := range []plans.Action{
		plans.Create, plans.Update, plans.Delete, plans.DeleteThenCreate,
		plans.CreateThenDelete, plans.ForgetThenCreate, plans.CreateThenForget,
		plans.Read,
	} {
		if counts[action] > 0 {
			renderer.Streams.Println(renderer.Colorize.Color(actionDescription(action)))
		}
	}
}

// HumanValueChanges renders a set of named value changes, such as output
// values, in the same way as the "Changes to Outputs" section of a plan.
func (renderer Renderer) HumanValueChanges(changes map[string]jsonplan.Change) string {
	diffs := make(map[string]computed.Diff, len(changes))
	for name, change := range changes {
		diffs[name] = differ.ComputeDiffForOutput(structured.FromJsonChange(change, attribute_path.AlwaysMatcher()))
	}
	return renderHumanDiffOutputs(renderer, diffs)
}

func shouldRenderChange(change diff) bool {
	action := jsonplan.UnmarshalActions(change.change.Change.Actions)
	if action == plans.NoOp && !change.Moved() && !change.Importing() {
		return false
	}
	return action != plans.Delete || change.change.Mode == jsonstate.ManagedResourceMode
}
