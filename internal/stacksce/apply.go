// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"context"
	"io"
	"sort"
	"time"

	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/stacksce/stacksce1"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// ApplyRequest describes an apply operation for one deployment.
type ApplyRequest struct {
	Deployment string
	Plan       *stacksce1.StackPlan
	Inputs     map[string]*stacks.DynamicValueWithSource

	// State is updated in place as changes are applied.
	State *stacksce1.StackState

	// Persist is called periodically with the updated state, and once more
	// at the end of the operation, so that a crash or interruption loses as
	// little as possible.
	Persist func(*stacksce1.StackState) error

	Progress Progress
}

// ApplyResult is the outcome of applying one deployment.
type ApplyResult struct {
	Deployment string

	Changes          stackdeploycfg.ChangeSummary
	ComponentChanges map[string]stackdeploycfg.ChangeSummary

	Diagnostics tfdiags.Diagnostics
}

// persistInterval is how often interim state snapshots are written during an
// apply, mirroring tfc-agent's periodic interim state uploads.
const persistInterval = 2 * time.Second

// Apply applies a plan to one deployment.
func (p *Prepared) Apply(ctx context.Context, req ApplyRequest) *ApplyResult {
	ret := &ApplyResult{
		Deployment:       req.Deployment,
		ComponentChanges: make(map[string]stackdeploycfg.ChangeSummary),
	}

	planStream, err := p.s.Stacks.OpenPlan(ctx)
	if err != nil {
		ret.Diagnostics = ret.Diagnostics.Append(rpcErrorDiag("Failed to open plan", err))
		return ret
	}
	for _, change := range req.Plan.PlannedChanges {
		for _, raw := range change.Raw {
			if err := planStream.Send(&stacks.OpenStackPlan_RequestItem{Raw: raw}); err != nil {
				ret.Diagnostics = ret.Diagnostics.Append(rpcErrorDiag("Failed to open plan", err))
				return ret
			}
		}
	}
	planResp, err := planStream.CloseAndRecv()
	if err != nil {
		ret.Diagnostics = ret.Diagnostics.Append(rpcErrorDiag("Failed to open plan", err))
		return ret
	}

	knownKeys := make([]string, 0, len(req.State.Descriptions))
	for k := range req.State.Descriptions {
		knownKeys = append(knownKeys, k)
	}
	sort.Strings(knownKeys)

	// The plan handle is consumed by ApplyStackChanges, so we don't need to
	// close it ourselves.
	stream, err := p.s.Stacks.ApplyStackChanges(ctx, &stacks.ApplyStackChanges_Request{
		StackConfigHandle:     p.Config,
		KnownDescriptionKeys:  knownKeys,
		PlanHandle:            planResp.PlanHandle,
		DependencyLocksHandle: p.DependencyLocks,
		ProviderCacheHandle:   p.ProviderCache,
		InputValues:           req.Inputs,
	})
	if err != nil {
		ret.Diagnostics = ret.Diagnostics.Append(rpcErrorDiag("Failed to apply stack changes", err))
		return ret
	}

	lastPersist := time.Now()
	dirty := false
	persist := func() {
		if req.Persist == nil || !dirty {
			return
		}
		if err := req.Persist(req.State); err != nil {
			ret.Diagnostics = ret.Diagnostics.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Failed to save deployment state",
				err.Error(),
			))
		}
		lastPersist = time.Now()
		dirty = false
	}
	defer persist()

	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			ret.Diagnostics = ret.Diagnostics.Append(rpcErrorDiag("Failed to apply stack changes", err))
			return ret
		}
		switch evt := msg.Event.(type) {
		case *stacks.ApplyStackChanges_Event_AppliedChange:
			ApplyChange(req.State, evt.AppliedChange)
			dirty = true
			if time.Since(lastPersist) > persistInterval {
				persist()
			}
		case *stacks.ApplyStackChanges_Event_Diagnostic:
			ret.Diagnostics = ret.Diagnostics.Append(diagFromProto(evt.Diagnostic))
		case *stacks.ApplyStackChanges_Event_Progress:
			handleProgress(req.Deployment, evt.Progress, req.Progress, ret.ComponentChanges)
		}
	}
	for _, cs := range ret.ComponentChanges {
		ret.Changes.Accumulate(cs)
	}
	return ret
}
