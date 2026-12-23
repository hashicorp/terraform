// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"context"
	"io"
	"sort"
	"strings"

	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/stacksce/stacksce1"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// Progress receives progress events while planning or applying a deployment.
type Progress interface {
	ComponentInstanceStatus(deployment string, evt *stacks.StackChangeProgress_ComponentInstanceStatus)
	ComponentInstanceChanges(deployment string, evt *stacks.StackChangeProgress_ComponentInstanceChanges)
	ResourceInstanceStatus(deployment string, evt *stacks.StackChangeProgress_ResourceInstanceStatus)
}

// PlanRequest describes a plan operation for one deployment.
type PlanRequest struct {
	Deployment string
	Mode       stacks.PlanMode
	PrevState  *stacksce1.StackState
	Inputs     map[string]*stacks.DynamicValueWithSource
	Progress   Progress
}

// PlanResult is the outcome of planning one deployment.
type PlanResult struct {
	Deployment string
	Plan       *stacksce1.StackPlan
	Applyable  bool
	Complete   bool

	Changes          stackdeploycfg.ChangeSummary
	ComponentChanges map[string]stackdeploycfg.ChangeSummary
	Rendered         *RenderedPlan

	Diagnostics tfdiags.Diagnostics
}

func (r *PlanResult) Errored() bool {
	return r.Diagnostics.HasErrors()
}

func (r *PlanResult) Descriptions() []*stacks.PlannedChange_ChangeDescription {
	return planDescriptions(r.Plan)
}

func planDescriptions(plan *stacksce1.StackPlan) []*stacks.PlannedChange_ChangeDescription {
	var ret []*stacks.PlannedChange_ChangeDescription
	for _, change := range plan.PlannedChanges {
		ret = append(ret, change.Descriptions...)
	}
	return ret
}

// SummarizePlan counts the changes in a saved plan from its change descriptions.
func SummarizePlan(plan *stacksce1.StackPlan) stackdeploycfg.ChangeSummary {
	var ret stackdeploycfg.ChangeSummary
	for _, cs := range summarizeComponents(planDescriptions(plan)) {
		ret.Accumulate(cs)
	}
	return ret
}

func summarizeComponents(descs []*stacks.PlannedChange_ChangeDescription) map[string]stackdeploycfg.ChangeSummary {
	ret := make(map[string]stackdeploycfg.ChangeSummary)
	for _, desc := range descs {
		var component string
		var cs stackdeploycfg.ChangeSummary
		switch desc := desc.Description.(type) {
		case *stacks.PlannedChange_ChangeDescription_ResourceInstancePlanned:
			ri := desc.ResourceInstancePlanned
			if ri.ResourceMode != stacks.ResourceMode_MANAGED {
				continue
			}
			action, err := actionFromProto(ri.Actions)
			if err != nil {
				continue
			}
			switch {
			case action.IsReplace():
				cs.Add++
				cs.Remove++
			case action == plans.Create:
				cs.Add++
			case action == plans.Update:
				cs.Change++
			case action == plans.Delete:
				cs.Remove++
			case action == plans.Forget:
				cs.Forget++
			default:
				if ri.Moved != nil {
					cs.Move++
				} else if ri.Imported != nil {
					cs.Import++
				} else {
					continue
				}
			}
			component = ri.Addr.ComponentInstanceAddr
		case *stacks.PlannedChange_ChangeDescription_ResourceInstanceDeferred:
			cs.Defer++
			component = desc.ResourceInstanceDeferred.ResourceInstance.Addr.ComponentInstanceAddr
		default:
			continue
		}
		cs.Total++
		total := ret[component]
		total.Accumulate(cs)
		ret[component] = total
	}
	return ret
}

// Plan creates a plan for one deployment.
func (p *Prepared) Plan(ctx context.Context, req PlanRequest) *PlanResult {
	ret := &PlanResult{
		Deployment: req.Deployment,
		Plan: &stacksce1.StackPlan{
			FormatVersion: 1,
			PlanMode:      req.Mode,
		},
		Complete:         true,
		ComponentChanges: make(map[string]stackdeploycfg.ChangeSummary),
	}

	stateHnd, closeState, diags := p.openState(ctx, req.PrevState)
	ret.Diagnostics = ret.Diagnostics.Append(diags)
	if diags.HasErrors() {
		return ret
	}
	defer closeState()

	stream, err := p.s.Stacks.PlanStackChanges(ctx, &stacks.PlanStackChanges_Request{
		PlanMode:              req.Mode,
		StackConfigHandle:     p.Config,
		PreviousStateHandle:   stateHnd,
		DependencyLocksHandle: p.DependencyLocks,
		ProviderCacheHandle:   p.ProviderCache,
		InputValues:           req.Inputs,
	})
	if err != nil {
		ret.Diagnostics = ret.Diagnostics.Append(rpcErrorDiag("Failed to plan stack changes", err))
		return ret
	}

	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			ret.Diagnostics = ret.Diagnostics.Append(rpcErrorDiag("Failed to plan stack changes", err))
			return ret
		}
		switch evt := msg.Event.(type) {
		case *stacks.PlanStackChanges_Event_PlannedChange:
			ret.Plan.PlannedChanges = append(ret.Plan.PlannedChanges, evt.PlannedChange)
			for _, desc := range evt.PlannedChange.Descriptions {
				switch desc := desc.Description.(type) {
				case *stacks.PlannedChange_ChangeDescription_PlanApplyable:
					ret.Applyable = desc.PlanApplyable
				case *stacks.PlannedChange_ChangeDescription_ComponentInstancePlanned:
					if !desc.ComponentInstancePlanned.PlanComplete {
						ret.Complete = false
					}
				}
			}
		case *stacks.PlanStackChanges_Event_Diagnostic:
			ret.Diagnostics = ret.Diagnostics.Append(diagFromProto(evt.Diagnostic))
		case *stacks.PlanStackChanges_Event_Progress:
			handleProgress(req.Deployment, evt.Progress, req.Progress, ret.ComponentChanges)
		}
	}

	for _, cs := range ret.ComponentChanges {
		ret.Changes.Accumulate(cs)
	}
	if ret.Changes.Defer > 0 {
		ret.Complete = false
	}
	if ret.Errored() {
		ret.Applyable = false
	}
	return ret
}

func handleProgress(deployment string, progress *stacks.StackChangeProgress, sink Progress, changes map[string]stackdeploycfg.ChangeSummary) {
	switch evt := progress.Event.(type) {
	case *stacks.StackChangeProgress_ComponentInstanceChanges_:
		c := evt.ComponentInstanceChanges
		changes[c.Addr.ComponentInstanceAddr] = stackdeploycfg.ChangeSummary{
			Total:  int(c.Total),
			Add:    int(c.Add),
			Change: int(c.Change),
			Import: int(c.Import),
			Remove: int(c.Remove),
			Move:   int(c.Move),
			Forget: int(c.Forget),
			Defer:  int(c.Defer),
		}
		if sink != nil {
			sink.ComponentInstanceChanges(deployment, c)
		}
	case *stacks.StackChangeProgress_ComponentInstanceStatus_:
		if sink != nil {
			sink.ComponentInstanceStatus(deployment, evt.ComponentInstanceStatus)
		}
	case *stacks.StackChangeProgress_ResourceInstanceStatus_:
		if sink != nil {
			sink.ResourceInstanceStatus(deployment, evt.ResourceInstanceStatus)
		}
	}
}

func (p *Prepared) openState(ctx context.Context, state *stacksce1.StackState) (int64, func(), tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	stream, err := p.s.Stacks.OpenState(ctx)
	if err != nil {
		return 0, nil, diags.Append(rpcErrorDiag("Failed to open prior state", err))
	}
	if state != nil {
		keys := make([]string, 0, len(state.Raw))
		for k := range state.Raw {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			err := stream.Send(&stacks.OpenStackState_RequestItem{
				Raw: &stacks.AppliedChange_RawChange{Key: k, Value: state.Raw[k]},
			})
			if err != nil {
				return 0, nil, diags.Append(rpcErrorDiag("Failed to open prior state", err))
			}
		}
	}
	resp, err := stream.CloseAndRecv()
	if err != nil {
		return 0, nil, diags.Append(rpcErrorDiag("Failed to open prior state", err))
	}
	return resp.StateHandle, func() {
		p.s.Stacks.CloseState(ctx, &stacks.CloseStackState_Request{StateHandle: resp.StateHandle})
	}, diags
}

func PlanModeString(mode stacks.PlanMode) string {
	return strings.ToLower(mode.String())
}
