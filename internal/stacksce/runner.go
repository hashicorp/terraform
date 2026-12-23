// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/zclconf/go-cty/cty"

	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/stacksce/stacksce1"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// UI is how the Runner reports progress and asks for approval. Terraform
// CLI implements it with its human-readable and JSON views.
type UI interface {
	Progress

	// PlanStarted is called before each plan of a deployment, including
	// re-plans, and ApplyStarted before each apply. Progress events for the
	// operation follow.
	PlanStarted(group *stackdeploycfg.Group, deployment string, mode stacks.PlanMode, round int)
	ApplyStarted(deployment string, round int)

	// DeploymentPlanned shows a plan to the operator.
	DeploymentPlanned(group *stackdeploycfg.Group, result *PlanResult, round int)

	// AutoApproveEvaluated reports the outcome of evaluating the auto-approve
	// rules for a plan.
	AutoApproveEvaluated(deployment string, result stackdeploycfg.AutoApproveResult)

	// ConfirmApply asks the operator to approve applying a plan.
	ConfirmApply(ctx context.Context, deployment string, round int) (bool, tfdiags.Diagnostics)

	// DeploymentApplied is called after each apply.
	DeploymentApplied(result *ApplyResult, outputs []OutputValue, round int)

	// DeploymentFinished is called once per deployment with its final status.
	DeploymentFinished(deployment string, status DeploymentStatus)

	// GroupAbandoned is called when a group stops early because its failure
	// tolerance was exceeded.
	GroupAbandoned(group *stackdeploycfg.Group, remaining []string)

	Diagnostics(diags tfdiags.Diagnostics)
}

// DeploymentStatus is the final status of a deployment run, using the same
// terms as HCP Terraform deployment runs.
type DeploymentStatus string

const (
	StatusSucceeded DeploymentStatus = "succeeded"
	StatusFailed    DeploymentStatus = "failed"
	StatusAbandoned DeploymentStatus = "abandoned"
	// StatusPlanned is used by "terraform plan", which never applies.
	StatusPlanned DeploymentStatus = "planned"
)

// Runner plans and applies the deployments of a stack.
type Runner struct {
	Prepared *Prepared
	Deploy   *stackdeploycfg.Config
	UI       UI

	// CLIVars are values from -var, -var-file and TF_VAR_ environment
	// variables. They are applied to every deployment, overriding the
	// deployment's own inputs.
	CLIVars map[string]stackdeploycfg.InputValue

	// Mode is the plan mode requested on the command line. Deployments with
	// destroy = true are always planned in destroy mode.
	Mode stacks.PlanMode

	// AutoApprove skips the approval prompt, like "terraform apply
	// -auto-approve". It's treated like an HCP Terraform operator approving
	// a whole run, so it's inherited by re-plans only up to
	// stackdeploycfg.MaxReplans.
	AutoApprove bool

	locals cty.Value
	stores map[stackdeploycfg.StoreAddr]map[string]cty.Value

	stopped atomic.Bool
}

// Stop gracefully stops the run, similar to when an operator cancels an HCPT run.
// Terraform Core is asked to stop the plan or apply in progress, which still records
// everything that finished in the deployment's state, and no further plans, prompts,
// applies or deployments are started.
func (r *Runner) Stop(ctx context.Context) error {
	r.stopped.Store(true)
	return r.Prepared.s.Stop(ctx)
}

func (r *Runner) Stopped() bool {
	return r.stopped.Load()
}

// Init evaluates the parts of the deployment configuration that are shared
// by all deployments.
func (r *Runner) Init() tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics
	locals, hclDiags := r.Deploy.EvaluateLocals()
	diags = diags.Append(hclDiags)
	stores, hclDiags := r.Deploy.LoadStores(locals)
	diags = diags.Append(hclDiags)
	r.locals = locals
	r.stores = stores
	return diags
}

// Inputs evaluates the input values for a deployment.
func (r *Runner) Inputs(deployment string) (map[string]*stacks.DynamicValueWithSource, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	vars := r.Prepared.InputVariables()
	inputs, hclDiags := r.Deploy.DeploymentInputs(deployment, r.locals, r.stores, vars)
	diags = diags.Append(hclDiags)
	if diags.HasErrors() {
		return nil, diags
	}
	if inputs == nil {
		inputs = make(map[string]stackdeploycfg.InputValue)
	}
	for name, v := range r.CLIVars {
		inputs[name] = v
	}
	ret, err := InputsToProto(inputs)
	if err != nil {
		return nil, diags.Append(tfdiags.Sourceless(tfdiags.Error, "Invalid input value", err.Error()))
	}
	return ret, diags
}

func (r *Runner) modeFor(deployment string) stacks.PlanMode {
	if d := r.Deploy.Deployments[deployment]; d != nil && d.Destroy {
		return stacks.PlanMode_DESTROY
	}
	return r.Mode
}

// planDeployment loads the deployment's current state and creates a plan
// for it.
func (r *Runner) planDeployment(ctx context.Context, group *stackdeploycfg.Group, deployment string, round int) *PlanResult {
	r.UI.PlanStarted(group, deployment, r.modeFor(deployment), round)
	result := &PlanResult{Deployment: deployment}
	inputs, diags := r.Inputs(deployment)
	if diags.HasErrors() {
		result.Diagnostics = diags
		result.Plan = &stacksce1.StackPlan{FormatVersion: 1}
		return result
	}
	state, err := LoadState(deployment)
	if err != nil {
		result.Diagnostics = diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to read deployment state", err.Error()))
		result.Plan = &stacksce1.StackPlan{FormatVersion: 1}
		return result
	}

	result = r.Prepared.Plan(ctx, PlanRequest{
		Deployment: deployment,
		Mode:       r.modeFor(deployment),
		PrevState:  state,
		Inputs:     inputs,
		Progress:   r.UI,
	})
	result.Diagnostics = diags.Append(result.Diagnostics)

	if !result.Errored() {
		rp, err := r.Prepared.RenderablePlan(ctx, result.Descriptions())
		if err != nil {
			result.Diagnostics = result.Diagnostics.Append(tfdiags.Sourceless(
				tfdiags.Warning,
				"Failed to render plan",
				fmt.Sprintf("The plan for deployment %q was created successfully but could not be rendered: %s.", deployment, err),
			))
		} else {
			// Prefer the counts Terraform Core reported while planning,
			// which are what HCP Terraform shows for each component.
			for _, c := range rp.Components {
				if cs, ok := result.ComponentChanges[c.Addr]; ok {
					c.Changes = cs
				}
			}
			result.Rendered = rp
		}
	}
	return result
}

// PlanAll plans every deployment, group by group, without applying anything.
// It returns the plans in deployment order.
func (r *Runner) PlanAll(ctx context.Context) ([]*PlanResult, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	var ret []*PlanResult
	for _, group := range r.Deploy.ResolvedGroups() {
		for _, deployment := range group.Deployments {
			if r.Stopped() {
				return ret, diags
			}
			result := r.planDeployment(ctx, group, deployment, 0)
			r.UI.DeploymentPlanned(group, result, 0)
			if !result.Errored() {
				r.evaluateAutoApprove(group, result, 0)
			}
			ret = append(ret, result)
			status := StatusPlanned
			if result.Errored() {
				status = StatusFailed
			}
			r.UI.DeploymentFinished(deployment, status)
			diags = diags.Append(result.Diagnostics)
		}
	}
	return ret, diags
}

func (r *Runner) evaluateAutoApprove(group *stackdeploycfg.Group, result *PlanResult, replans int) stackdeploycfg.AutoApproveResult {
	pc := stackdeploycfg.PlanContext{
		Deployment:       result.Deployment,
		Mode:             PlanModeString(result.Plan.PlanMode),
		Applyable:        result.Applyable,
		Success:          !result.Errored(),
		Replans:          replans,
		Changes:          result.Changes,
		ComponentChanges: result.ComponentChanges,
	}
	for _, diag := range result.Diagnostics {
		desc := diag.Description()
		ds := stackdeploycfg.DiagSummary{Summary: desc.Summary, Detail: desc.Detail}
		if diag.Severity() == tfdiags.Error {
			pc.Errors = append(pc.Errors, ds)
		} else {
			pc.Warnings = append(pc.Warnings, ds)
		}
	}
	aa, hclDiags := r.Deploy.EvaluateAutoApprove(group, pc, r.locals)
	if len(hclDiags) > 0 {
		r.UI.Diagnostics(tfdiags.Diagnostics(nil).Append(hclDiags))
	}
	r.UI.AutoApproveEvaluated(result.Deployment, aa)
	return aa
}

// ApplyAll plans and applies every deployment, group by group, following
// HCP Terraform's deployment run lifecycle:
//
//   - Each group's deployments are planned up front if the group uses eager
//     planning (the default), or one at a time otherwise.
//   - Each plan is applied if it's auto-approved by the group's rules (an
//     empty plan always is), if -auto-approve was given, or if the operator
//     approves it at the prompt.
//   - After applying a plan with changes the deployment is re-planned, and
//     this repeats until a plan is empty (the deployment has converged) or
//     the re-plan limit is reached. This is what resolves deferred changes.
//   - A group stops early once more deployments have failed than its
//     failure_tolerance allows.
func (r *Runner) ApplyAll(ctx context.Context) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics
	for _, group := range r.Deploy.ResolvedGroups() {
		diags = diags.Append(r.applyGroup(ctx, group))
	}
	return diags
}

func (r *Runner) applyGroup(ctx context.Context, group *stackdeploycfg.Group) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics

	// With eager planning, similar to HCPT, every deployment in the group
	// is planned before any is applied, so that problems show up early.
	initialPlans := make(map[string]*PlanResult)
	if group.EagerPlan {
		for _, deployment := range group.Deployments {
			if r.Stopped() {
				break
			}
			initialPlans[deployment] = r.planDeployment(ctx, group, deployment, 0)
		}
	}

	failures := 0
	for i, deployment := range group.Deployments {
		if r.Stopped() {
			for _, name := range group.Deployments[i:] {
				r.UI.DeploymentFinished(name, StatusAbandoned)
			}
			break
		}
		if group.FailureTolerance != nil && failures > *group.FailureTolerance {
			remaining := group.Deployments[i:]
			for _, name := range remaining {
				r.UI.DeploymentFinished(name, StatusAbandoned)
			}
			r.UI.GroupAbandoned(group, remaining)
			break
		}

		status, moreDiags := r.runDeployment(ctx, group, deployment, initialPlans[deployment], 0)
		diags = diags.Append(moreDiags)
		if status == StatusFailed {
			failures++
		}
		r.UI.DeploymentFinished(deployment, status)
	}
	return diags
}

// runDeployment runs the plan/approve/apply loop for one deployment until it
// converges. firstRound is the number of plans already applied in this run.
func (r *Runner) runDeployment(ctx context.Context, group *stackdeploycfg.Group, deployment string, plan *PlanResult, firstRound int) (DeploymentStatus, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics

	unlock, err := LockState(deployment, "apply")
	if err != nil {
		return StatusFailed, diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to lock deployment state", err.Error()))
	}
	defer unlock()

	for round := firstRound; ; round++ {
		if r.Stopped() {
			return StatusAbandoned, diags
		}
		if plan == nil || round > firstRound {
			plan = r.planDeployment(ctx, group, deployment, round)
		}
		r.UI.DeploymentPlanned(group, plan, round)
		if r.Stopped() {
			return StatusAbandoned, diags
		}
		if plan.Errored() {
			return StatusFailed, diags
		}

		approved := false
		aa := r.evaluateAutoApprove(group, plan, round)
		switch {
		case aa.Approved:
			approved = true
		case r.AutoApprove && round < stackdeploycfg.MaxReplans:
			approved = true
		case round >= stackdeploycfg.MaxReplans:
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Warning,
				"Deployment did not converge",
				fmt.Sprintf("Deployment %q still had changes after %d plans, so Terraform stopped re-planning it. Run \"terraform apply\" again to continue.", deployment, round+1),
			))
			return StatusAbandoned, diags
		default:
			ok, moreDiags := r.UI.ConfirmApply(ctx, deployment, round)
			if r.Stopped() {
				// Interrupting the prompt also fails it; that's not worth
				// reporting separately.
				return StatusAbandoned, diags
			}
			diags = diags.Append(moreDiags)
			if moreDiags.HasErrors() {
				return StatusFailed, diags
			}
			approved = ok
		}
		if !approved {
			return StatusAbandoned, diags
		}

		applied, moreDiags := r.applyPlan(ctx, deployment, plan.Plan, round)
		diags = diags.Append(moreDiags)
		if r.Stopped() {
			return StatusAbandoned, diags
		}
		if moreDiags.HasErrors() || applied.Diagnostics.HasErrors() {
			return StatusFailed, diags
		}

		// An applied plan with no changes means the deployment has
		// converged. A refresh-only plan never leads to a re-plan.
		if plan.Changes.Total == 0 || plan.Plan.PlanMode == stacks.PlanMode_REFRESH_ONLY {
			return StatusSucceeded, diags
		}
	}
}

// ApplySaved applies a previously-saved plan, then continues with the usual
// convergence loop for any deployment whose plan had changes.
func (r *Runner) ApplySaved(ctx context.Context, saved *SavedPlan) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics

	for _, d := range saved.Manifest.Deployments {
		checksum, err := StateChecksum(d.Name)
		if err != nil {
			return diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to read deployment state", err.Error()))
		}
		if checksum != d.PriorStateChecksum {
			return diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Saved plan is stale",
				fmt.Sprintf("The state for deployment %q has changed since this plan was created, so the plan can no longer be applied. Create a new plan and try again.", d.Name),
			))
		}
	}

	groupOf := make(map[string]*stackdeploycfg.Group)
	for _, g := range r.Deploy.ResolvedGroups() {
		for _, name := range g.Deployments {
			groupOf[name] = g
		}
	}

	for _, d := range saved.Manifest.Deployments {
		if r.Stopped() {
			r.UI.DeploymentFinished(d.Name, StatusAbandoned)
			continue
		}
		group := groupOf[d.Name]
		if group == nil {
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Deployment no longer declared",
				fmt.Sprintf("The saved plan includes deployment %q, which is no longer declared in the deployment configuration.", d.Name),
			))
			continue
		}
		status, moreDiags := r.applySavedDeployment(ctx, group, d.Name, saved.Plans[d.Name])
		diags = diags.Append(moreDiags)
		r.UI.DeploymentFinished(d.Name, status)
	}
	return diags
}

func (r *Runner) applySavedDeployment(ctx context.Context, group *stackdeploycfg.Group, deployment string, plan *stacksce1.StackPlan) (DeploymentStatus, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	unlock, err := LockState(deployment, "apply")
	if err != nil {
		return StatusFailed, diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to lock deployment state", err.Error()))
	}

	applied, moreDiags := r.applyPlan(ctx, deployment, plan, 0)
	diags = diags.Append(moreDiags)
	unlock()
	if r.Stopped() {
		return StatusAbandoned, diags
	}
	if moreDiags.HasErrors() || applied.Diagnostics.HasErrors() {
		return StatusFailed, diags
	}
	if SummarizePlan(plan).Total == 0 || plan.PlanMode == stacks.PlanMode_REFRESH_ONLY {
		return StatusSucceeded, diags
	}

	// Applying a saved plan is an explicit approval of that plan only, so
	// any further rounds go through the normal approval rules.
	status, moreDiags := r.runDeployment(ctx, group, deployment, nil, 1)
	return status, diags.Append(moreDiags)
}

func (r *Runner) applyPlan(ctx context.Context, deployment string, plan *stacksce1.StackPlan, round int) (*ApplyResult, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	inputs, moreDiags := r.Inputs(deployment)
	diags = diags.Append(moreDiags)
	if moreDiags.HasErrors() {
		return &ApplyResult{Deployment: deployment}, diags
	}
	state, err := LoadState(deployment)
	if err != nil {
		return &ApplyResult{Deployment: deployment}, diags.Append(tfdiags.Sourceless(tfdiags.Error, "Failed to read deployment state", err.Error()))
	}
	previouslyNull := make(map[string]bool)
	if before, err := StateOutputs(state); err == nil {
		for _, o := range before {
			previouslyNull[o.Name] = o.Value.IsNull()
		}
	}

	r.UI.ApplyStarted(deployment, round)
	result := r.Prepared.Apply(ctx, ApplyRequest{
		Deployment: deployment,
		Plan:       plan,
		Inputs:     inputs,
		State:      state,
		Persist: func(s *stacksce1.StackState) error {
			return SaveState(deployment, s)
		},
		Progress: r.UI,
	})

	outputs, err := StateOutputs(state)
	if err != nil {
		diags = diags.Append(tfdiags.Sourceless(tfdiags.Warning, "Failed to read output values", err.Error()))
	}
	for i := range outputs {
		wasNull, existed := previouslyNull[outputs[i].Name]
		outputs[i].PreviouslyNull = !existed || wasNull
	}
	r.UI.DeploymentApplied(result, outputs, round)
	return result, diags
}
