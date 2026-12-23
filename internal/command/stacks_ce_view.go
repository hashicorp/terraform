// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/hashicorp/terraform/internal/command/jsonformat"
	"github.com/hashicorp/terraform/internal/command/jsonplan"
	"github.com/hashicorp/terraform/internal/command/views"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/repl"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/stacksce"
	"github.com/hashicorp/terraform/internal/terraform"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

type stacksCEView struct {
	meta         *Meta
	json         bool
	inputEnabled bool
	jsonView     *views.JSONView

	mu sync.Mutex

	plannedActions   map[string]map[string]plans.Action
	statuses         map[string]stacksce.DeploymentStatus
	order            []string
	componentChanges map[string]stackdeploycfg.ChangeSummary

	quiet bool

	// sources caches the content of the configuration files that
	// diagnostics refer to, for source snippets.
	sources map[string][]byte
}

var _ stacksce.UI = (*stacksCEView)(nil)

func newStacksCEView(m *Meta, json, inputEnabled bool) *stacksCEView {
	v := &stacksCEView{
		meta:           m,
		json:           json,
		inputEnabled:   inputEnabled,
		plannedActions: make(map[string]map[string]plans.Action),
		statuses:       make(map[string]stacksce.DeploymentStatus),
		sources:        make(map[string][]byte),

		componentChanges: make(map[string]stackdeploycfg.ChangeSummary),
	}
	m.View.SetConfigSources(v.configSources)
	if json {
		v.jsonView = views.NewJSONView(m.View)
	}
	return v
}

func (v *stacksCEView) colorize(s string) string {
	return v.meta.Colorize().Color(s)
}
func (v *stacksCEView) Message(msg string) {
	if v.json {
		return
	}
	v.meta.Streams.Println(v.colorize(msg))
}

func (v *stacksCEView) emit(typ, message string, fields map[string]any) {
	obj := map[string]any{
		"@level":     "info",
		"@message":   message,
		"@module":    "terraform.ui",
		"@timestamp": time.Now().Format(time.RFC3339Nano),
		"type":       typ,
	}
	for k, val := range fields {
		obj[k] = val
	}
	src, err := json.Marshal(obj)
	if err != nil {
		return
	}
	v.meta.Streams.Println(string(src))
}

func (v *stacksCEView) Diagnostics(diags tfdiags.Diagnostics) {
	if len(diags) == 0 {
		return
	}
	v.loadDiagnosticSources(diags)
	if v.json {
		v.jsonView.Diagnostics(diags)
		return
	}
	v.meta.View.Diagnostics(diags)
}

// loadDiagnosticSources reads the files that the given diagnostics refer to,
// so that they can be rendered with source snippets.
//
// Normally we get these from the configuration parser, but stack diagnostics
// come from Terraform Core over the RPC API with only a source address and
// a position, so each file is found again on demand, as tfc-agent does.
func (v *stacksCEView) loadDiagnosticSources(diags tfdiags.Diagnostics) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, diag := range diags {
		src := diag.Source()
		for _, rng := range []*tfdiags.SourceRange{src.Subject, src.Context} {
			if rng == nil || rng.Filename == "" {
				continue
			}
			if _, done := v.sources[rng.Filename]; done {
				continue
			}
			content, err := stacksce.ReadSourceFile(rng.Filename)
			if err != nil {
				log.Printf("[TRACE] stacks: no source snippet for %s: %s", rng.Filename, err)
			}
			v.sources[rng.Filename] = content
		}
	}
}

func (v *stacksCEView) configSources() map[string][]byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	ret := make(map[string][]byte, len(v.sources))
	for name, content := range v.sources {
		if content != nil {
			ret[name] = content
		}
	}
	return ret
}

func (v *stacksCEView) PlanStarted(group *stackdeploycfg.Group, deployment string, mode stacks.PlanMode, round int) {
	v.mu.Lock()
	clear(v.componentChanges)
	v.quiet = false
	v.mu.Unlock()

	if v.json {
		v.emit("stacks_plan_started", fmt.Sprintf("%s: Planning", deployment), map[string]any{
			"deployment": deployment,
			"group":      group.Name,
			"round":      round,
			"mode":       stacksce.PlanModeString(mode),
		})
		return
	}

	msg := fmt.Sprintf("Planning deployment %q", deployment)
	if round > 0 {
		msg = fmt.Sprintf("Re-planning deployment %q (re-plan %d)", deployment, round)
	}
	v.Message("\n[reset][bold]" + msg + "...")
}

func (v *stacksCEView) deploymentHeader(group *stackdeploycfg.Group, deployment string, mode stacks.PlanMode, round int) {
	header := fmt.Sprintf("Deployment: %s", deployment)
	if !group.Implicit {
		header += fmt.Sprintf(" (deployment group %q)", group.Name)
	}
	if round > 0 {
		header += fmt.Sprintf(" — re-plan %d", round)
	}
	v.Message("\n[reset][bold]" + header)
	v.Message("[reset][bold]" + strings.Repeat("─", len([]rune(header))))
	if mode == stacks.PlanMode_DESTROY {
		v.Message("[reset][yellow]This deployment is being destroyed.")
	}
}

func (v *stacksCEView) ApplyStarted(deployment string, round int) {
	v.mu.Lock()
	clear(v.componentChanges)
	quiet := v.quiet
	v.mu.Unlock()

	if v.json {
		v.emit("stacks_apply_started", fmt.Sprintf("%s: Applying", deployment), map[string]any{
			"deployment": deployment,
			"round":      round,
		})
		return
	}
	if !quiet {
		v.Message(fmt.Sprintf("\n[reset][bold]Applying deployment %q...", deployment))
	}
}

func (v *stacksCEView) ComponentInstanceChanges(deployment string, evt *stacks.StackChangeProgress_ComponentInstanceChanges) {
	cs := stackdeploycfg.ChangeSummary{
		Total:  int(evt.Total),
		Add:    int(evt.Add),
		Change: int(evt.Change),
		Import: int(evt.Import),
		Remove: int(evt.Remove),
		Move:   int(evt.Move),
		Forget: int(evt.Forget),
		Defer:  int(evt.Defer),
	}
	if v.json {
		v.emit("stacks_component_changes", fmt.Sprintf("%s: %s %s", deployment, evt.Addr.ComponentInstanceAddr, summaryString(cs)), map[string]any{
			"deployment":         deployment,
			"component_instance": evt.Addr.ComponentInstanceAddr,
			"changes":            summaryJSON(cs),
		})
		return
	}
	v.mu.Lock()
	v.componentChanges[deployment+"."+evt.Addr.ComponentInstanceAddr] = cs
	v.mu.Unlock()
}

func (v *stacksCEView) ComponentInstanceStatus(deployment string, evt *stacks.StackChangeProgress_ComponentInstanceStatus) {
	if v.json {
		v.emit("stacks_component_status", fmt.Sprintf("%s: %s %s", deployment, evt.Addr.ComponentInstanceAddr, strings.ToLower(evt.Status.String())), map[string]any{
			"deployment":         deployment,
			"component_instance": evt.Addr.ComponentInstanceAddr,
			"status":             strings.ToLower(evt.Status.String()),
		})
		return
	}

	addr := deployment + "." + evt.Addr.ComponentInstanceAddr
	v.mu.Lock()
	cs, haveChanges := v.componentChanges[addr]
	quiet := v.quiet
	v.mu.Unlock()
	if quiet {
		return
	}
	counts := ""
	if haveChanges {
		counts = componentChangesString(cs, 0)
		if counts == "" {
			counts = "no changes"
		}
		counts = " (" + counts + ")"
	}

	var msg string
	switch evt.Status {
	case stacks.StackChangeProgress_ComponentInstanceStatus_PLANNING:
		msg = "Planning..."
	case stacks.StackChangeProgress_ComponentInstanceStatus_PLANNED:
		msg = "Plan complete" + counts
	case stacks.StackChangeProgress_ComponentInstanceStatus_DEFERRED:
		msg = "[cyan]Plan complete, with deferred changes[reset]" + counts
	case stacks.StackChangeProgress_ComponentInstanceStatus_APPLYING:
		msg = "Applying..."
	case stacks.StackChangeProgress_ComponentInstanceStatus_APPLIED:
		msg = "Apply complete"
	case stacks.StackChangeProgress_ComponentInstanceStatus_ERRORED:
		msg = "[red]Failed"
	default:
		// Pending components haven't started yet, which isn't worth a line.
		return
	}
	v.Message(fmt.Sprintf("[reset][bold]%s: [reset]%s", addr, msg))
}

func (v *stacksCEView) ResourceInstanceStatus(deployment string, evt *stacks.StackChangeProgress_ResourceInstanceStatus) {
	addr := evt.Addr.ComponentInstanceAddr + "." + evt.Addr.ResourceInstanceAddr
	if evt.Addr.DeposedKey != "" {
		addr += " (deposed object " + evt.Addr.DeposedKey + ")"
	}
	status := evt.Status
	if v.json {
		v.emit("stacks_resource_status", fmt.Sprintf("%s: %s %s", deployment, addr, strings.ToLower(status.String())), map[string]any{
			"deployment": deployment,
			"resource":   addr,
			"status":     strings.ToLower(status.String()),
		})
		return
	}

	v.mu.Lock()
	action, ok := v.plannedActions[evt.Addr.ComponentInstanceAddr][evt.Addr.ResourceInstanceAddr+evt.Addr.DeposedKey]
	v.mu.Unlock()
	if !ok {
		return
	}
	var progress, done string
	switch action {
	case plans.Create:
		progress, done = "Creating...", "Creation complete"
	case plans.Update:
		progress, done = "Modifying...", "Modifications complete"
	case plans.Delete:
		progress, done = "Destroying...", "Destruction complete"
	case plans.DeleteThenCreate, plans.CreateThenDelete:
		progress, done = "Replacing...", "Replacement complete"
	case plans.Read:
		progress, done = "Reading...", "Read complete"
	case plans.Forget:
		progress, done = "Removing from state...", "Removed from state"
	default:
		return
	}
	prefix := v.colorize(fmt.Sprintf("[reset][bold]%s.%s: [reset]", deployment, addr))
	switch status {
	case stacks.StackChangeProgress_ResourceInstanceStatus_APPLYING:
		v.meta.Streams.Println(prefix + progress)
	case stacks.StackChangeProgress_ResourceInstanceStatus_APPLIED:
		v.meta.Streams.Println(prefix + done)
	case stacks.StackChangeProgress_ResourceInstanceStatus_ERRORED:
		v.meta.Streams.Println(prefix + v.colorize("[red]Failed"))
	}
}

func (v *stacksCEView) DeploymentPlanned(group *stackdeploycfg.Group, result *stacksce.PlanResult, round int) {
	rendered := result.Rendered
	v.rememberPlannedActions(result)

	if v.json {
		fields := map[string]any{
			"deployment": result.Deployment,
			"group":      group.Name,
			"round":      round,
			"mode":       stacksce.PlanModeString(result.Plan.PlanMode),
			"applyable":  result.Applyable,
			"complete":   result.Complete,
			"errored":    result.Errored(),
			"changes":    summaryJSON(result.Changes),
		}
		if rendered != nil {
			var components []map[string]any
			for _, c := range rendered.Components {
				components = append(components, map[string]any{
					"address":  c.Addr,
					"action":   strings.ToLower(c.Action.String()),
					"complete": c.Complete,
					"changes":  summaryJSON(c.Changes),
				})
			}
			fields["components"] = components
			fields["input_changes"] = rendered.InputChanges
			fields["resource_changes"] = rendered.Plan.ResourceChanges
			fields["deferred_changes"] = rendered.Plan.DeferredChanges
			fields["action_invocations"] = rendered.Plan.ActionInvocations
			fields["output_changes"] = rendered.Plan.OutputChanges
		}
		v.emit("stacks_deployment_planned", fmt.Sprintf("%s: Plan: %s", result.Deployment, summaryString(result.Changes)), fields)
		v.Diagnostics(result.Diagnostics)
		return
	}

	v.mu.Lock()
	v.quiet = false
	v.mu.Unlock()
	if round > 0 && !result.Errored() && result.Changes.Total == 0 {
		v.mu.Lock()
		v.quiet = true
		v.mu.Unlock()
		v.Message(fmt.Sprintf("\n[reset][bold][green]Deployment %q has converged.[reset] A follow-up plan found no further changes.", result.Deployment))
		v.Diagnostics(result.Diagnostics)
		return
	}

	v.deploymentHeader(group, result.Deployment, result.Plan.PlanMode, round)
	v.Diagnostics(result.Diagnostics)
	if rendered == nil {
		return
	}
	v.renderDeploymentPlan(result, rendered)
}

// renderDeploymentPlan prints a deployment plan, mirroring HCPT's plan view as best we can.
func (v *stacksCEView) renderDeploymentPlan(result *stacksce.PlanResult, rendered *stacksce.RenderedPlan) {
	renderer := jsonformat.Renderer{
		Streams:             v.meta.Streams,
		Colorize:            v.meta.Colorize(),
		RunningInAutomation: v.meta.RunningInAutomation,
	}
	mode := uiPlanMode(result.Plan.PlanMode)

	if inputs := renderer.HumanValueChanges(rendered.InputChanges); inputs != "" {
		v.Message("\n[reset][bold]Changes to Inputs:[reset]")
		v.meta.Streams.Println(inputs)
	}

	bodies := make([]string, len(rendered.Components))
	anyChanges := false
	for i, c := range rendered.Components {
		bodies[i] = renderer.HumanPlanBody(c.Plan, mode)
		for _, deferred := range c.DeferredActions {
			if bodies[i] != "" {
				bodies[i] += "\n\n"
			}
			bodies[i] += v.colorize(fmt.Sprintf("[bold]  # %s[reset] was deferred\n  #[reset] (%s)", deferred.ActionInvocation.Address, stacksCEDeferredReason(deferred.Reason)))
		}
		if bodies[i] != "" {
			anyChanges = true
		}
	}
	if anyChanges {
		renderer.RenderHumanActionLegend(rendered.Plan.ResourceChanges)
	}

	for i, c := range rendered.Components {
		line := "[reset][bold]" + c.Addr + "[reset]"
		switch {
		case strings.Contains(c.Addr, "[*]"):
			line += " [yellow](instances not yet known)[reset]"
		case c.Action == plans.Delete:
			line += " [red](destroy all)[reset]"
		case c.Action == plans.Forget:
			line += " [red](forget all)[reset]"
		}
		counts := componentChangesString(c.Changes, c.ActionCount())
		if counts == "" && bodies[i] == "" {
			counts = "No changes."
		}
		if counts != "" {
			line += "  " + counts
		}
		v.Message("\n" + line)
		if bodies[i] != "" {
			v.meta.Streams.Println()
			v.meta.Streams.Println(indentLines(bodies[i], "  "))
		}
	}

	outputs := renderer.HumanValueChanges(rendered.Plan.OutputChanges)
	switch {
	case anyChanges:
		summary := "\n[reset][bold]Plan:[reset] " + summaryString(result.Changes)
		if n := len(rendered.Plan.ActionInvocations); n > 0 {
			summary += fmt.Sprintf(" Actions: %d to invoke.", n)
		}
		v.Message(summary)
	case outputs == "":
		switch result.Plan.PlanMode {
		case stacks.PlanMode_DESTROY:
			v.Message("\n[reset][bold][green]No changes.[reset][bold] No objects need to be destroyed.[reset]")
		default:
			v.Message("\n[reset][bold][green]No changes.[reset][bold] Your infrastructure matches the configuration.[reset]")
		}
	}

	if outputs != "" {
		v.Message("\n[reset][bold]Changes to Outputs:[reset]")
		v.meta.Streams.Println(outputs)
	}

	if !result.Complete {
		v.Message("\n[reset][yellow]Some changes were deferred.[reset] After this plan is applied, Terraform will plan this\ndeployment again to make progress on the deferred changes.")
	}
}

func componentChangesString(cs stackdeploycfg.ChangeSummary, actions int) string {
	var parts []string
	add := func(color, label string, n int) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s%s %d[reset]", color, label, n))
		}
	}
	add("[green]", "Add", cs.Add)
	add("[yellow]", "Change", cs.Change)
	add("[cyan]", "Import", cs.Import)
	add("[red]", "Remove", cs.Remove)
	add("[cyan]", "Defer", cs.Defer)
	add("", "Invoke", actions)
	known := cs.Add + cs.Change + cs.Import + cs.Remove + cs.Defer + cs.Move + cs.Forget
	if others := cs.Move + cs.Forget + max(cs.Total-known, 0); others > 0 {
		if others == 1 {
			parts = append(parts, "(1 other)")
		} else {
			parts = append(parts, fmt.Sprintf("(%d others)", others))
		}
	}
	return strings.Join(parts, ", ")
}

func stacksCEDeferredReason(reason string) string {
	switch reason {
	case jsonplan.DeferredReasonInstanceCountUnknown:
		return "because the number of instances is unknown"
	case jsonplan.DeferredReasonResourceConfigUnknown:
		return "because the resource configuration is unknown"
	case jsonplan.DeferredReasonProviderConfigUnknown:
		return "because the provider configuration is unknown"
	case jsonplan.DeferredReasonDeferredPrereq:
		return "because a prerequisite is deferred"
	case jsonplan.DeferredReasonAbsentPrereq:
		return "because a prerequisite has not yet been created"
	default:
		return "for an unknown reason"
	}
}

func indentLines(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = prefix + line
		}
	}
	return strings.Join(lines, "\n")
}

func (v *stacksCEView) rememberPlannedActions(result *stacksce.PlanResult) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, desc := range result.Descriptions() {
		ri, ok := desc.Description.(*stacks.PlannedChange_ChangeDescription_ResourceInstancePlanned)
		if !ok {
			continue
		}
		addr := ri.ResourceInstancePlanned.Addr
		action := plans.NoOp
		for _, a := range []plans.Action{plans.Create, plans.Update, plans.Delete, plans.DeleteThenCreate, plans.CreateThenDelete, plans.Read, plans.Forget} {
			want, _ := stacks.ChangeTypesForPlanAction(a)
			if equalChangeTypes(want, ri.ResourceInstancePlanned.Actions) {
				action = a
			}
		}
		m, ok := v.plannedActions[addr.ComponentInstanceAddr]
		if !ok {
			m = make(map[string]plans.Action)
			v.plannedActions[addr.ComponentInstanceAddr] = m
		}
		m[addr.ResourceInstanceAddr+addr.DeposedKey] = action
	}
}

func equalChangeTypes(a, b []stacks.ChangeType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func uiPlanMode(mode stacks.PlanMode) plans.Mode {
	switch mode {
	case stacks.PlanMode_DESTROY:
		return plans.DestroyMode
	case stacks.PlanMode_REFRESH_ONLY:
		return plans.RefreshOnlyMode
	default:
		return plans.NormalMode
	}
}

func (v *stacksCEView) AutoApproveEvaluated(deployment string, result stackdeploycfg.AutoApproveResult) {
	if v.json {
		var rules []map[string]any
		for _, r := range result.Rules {
			rules = append(rules, map[string]any{
				"name":     r.Name,
				"status":   r.Status.String(),
				"built_in": r.BuiltIn,
				"reasons":  r.Reasons,
			})
		}
		v.emit("stacks_auto_approve", fmt.Sprintf("%s: auto-approve %t", deployment, result.Approved), map[string]any{
			"deployment": deployment,
			"approved":   result.Approved,
			"rules":      rules,
		})
		return
	}
	if !result.Approved {
		return
	}
	matched := result.MatchedRules()
	for _, name := range matched {
		if name == "empty_plan" {
			return
		}
	}
	v.Message(fmt.Sprintf("\n[reset][bold]Auto-approve:[reset] the plan for %q matches auto-approve rule(s): %s", deployment, strings.Join(matched, ", ")))
}

func (v *stacksCEView) ConfirmApply(ctx context.Context, deployment string, round int) (bool, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	if v.json || !v.inputEnabled {
		return false, diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"No approval for deployment plan",
			fmt.Sprintf("The plan for deployment %q needs approval, but Terraform can't prompt for it because interactive input is disabled. Use -auto-approve, or add a deployment_auto_approve rule to the deployment's group.", deployment),
		))
	}
	answer, err := v.meta.UIInput().Input(ctx, &terraform.InputOpts{
		Id:    "approve-" + deployment,
		Query: fmt.Sprintf("\nDo you want to apply the plan for deployment %q?", deployment),
		Description: "Terraform will perform the actions described above for this deployment.\n" +
			"Only 'yes' will be accepted to approve.",
	})
	if err != nil {
		return false, diags.Append(fmt.Errorf("error asking for approval: %w", err))
	}
	if answer != "yes" {
		v.Message(fmt.Sprintf("\n[reset]Skipped deployment %q.", deployment))
		return false, diags
	}
	return true, diags
}

func (v *stacksCEView) DeploymentApplied(result *stacksce.ApplyResult, outputs []stacksce.OutputValue, round int) {
	if v.json {
		outs := make(map[string]any)
		for _, o := range outputs {
			if o.Sensitive {
				outs[o.Name] = map[string]any{"sensitive": true}
				continue
			}
			outs[o.Name] = map[string]any{"sensitive": false, "value": json.RawMessage(ctyJSON(o.Value))}
		}
		v.emit("stacks_deployment_applied", fmt.Sprintf("%s: Apply complete! %s", result.Deployment, appliedString(result.Changes)), map[string]any{
			"deployment": result.Deployment,
			"round":      round,
			"errored":    result.Diagnostics.HasErrors(),
			"changes":    summaryJSON(result.Changes),
			"outputs":    outs,
		})
		v.Diagnostics(result.Diagnostics)
		return
	}

	v.Diagnostics(result.Diagnostics)
	if result.Diagnostics.HasErrors() {
		return
	}
	if result.Changes.Total == 0 && round > 0 {
		return
	}
	v.Message(fmt.Sprintf("\n[reset][bold][green]Deployment %q apply complete! %s", result.Deployment, appliedString(result.Changes)))
	// Like HCPT, omit outputs that were null and are still null,
	// such as outputs that refer to a component whose changes were deferred.
	var shown []stacksce.OutputValue
	for _, o := range outputs {
		if !o.IsUnsetNoChange() {
			shown = append(shown, o)
		}
	}
	if len(shown) > 0 {
		v.Message("[reset][bold][green]\nOutputs:\n")
		for _, o := range shown {
			if o.Sensitive {
				v.meta.Streams.Printf("%s = <sensitive>\n", o.Name)
				continue
			}
			v.meta.Streams.Printf("%s = %s\n", o.Name, repl.FormatValue(o.Value, 0))
		}
	}
}

func (v *stacksCEView) DeploymentFinished(deployment string, status stacksce.DeploymentStatus) {
	v.mu.Lock()
	if _, seen := v.statuses[deployment]; !seen {
		v.order = append(v.order, deployment)
	}
	v.statuses[deployment] = status
	v.mu.Unlock()
	if v.json {
		v.emit("stacks_deployment_finished", fmt.Sprintf("%s: %s", deployment, status), map[string]any{
			"deployment": deployment,
			"status":     string(status),
		})
	}
}

func (v *stacksCEView) GroupAbandoned(group *stackdeploycfg.Group, remaining []string) {
	msg := fmt.Sprintf("Deployment group %q exceeded its failure tolerance, so the remaining deployments were abandoned: %s", group.Name, strings.Join(remaining, ", "))
	if v.json {
		v.emit("stacks_group_abandoned", msg, map[string]any{"group": group.Name, "deployments": remaining})
		return
	}
	v.Message("\n[reset][bold][red]" + msg)
}

func (v *stacksCEView) anyFailed() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, s := range v.statuses {
		if s == stacksce.StatusFailed {
			return true
		}
	}
	return false
}

func (v *stacksCEView) PlanSummary(results []*stacksce.PlanResult) {
	if v.json || len(results) == 0 {
		return
	}
	v.Message("\n[reset][bold]Stack plan summary")
	v.Message("[reset][bold]──────────────────")
	width := 0
	for _, r := range results {
		if len(r.Deployment) > width {
			width = len(r.Deployment)
		}
	}
	for _, r := range results {
		var desc string
		switch {
		case r.Errored():
			desc = "[red]Plan failed"
		case r.Changes.Total == 0:
			desc = "No changes"
		default:
			desc = summaryString(r.Changes)
		}
		v.Message(fmt.Sprintf("[reset]  %-*s  %s", width, r.Deployment, desc))
	}
}

func (v *stacksCEView) ApplySummary() {
	if v.json {
		return
	}
	v.mu.Lock()
	order := append([]string(nil), v.order...)
	statuses := make(map[string]stacksce.DeploymentStatus, len(v.statuses))
	for k, s := range v.statuses {
		statuses[k] = s
	}
	v.mu.Unlock()
	if len(order) == 0 {
		return
	}
	v.Message("\n[reset][bold]Stack apply summary")
	v.Message("[reset][bold]───────────────────")
	width := 0
	for _, name := range order {
		if len(name) > width {
			width = len(name)
		}
	}
	for _, name := range order {
		color := "[green]"
		switch statuses[name] {
		case stacksce.StatusFailed:
			color = "[red]"
		case stacksce.StatusAbandoned:
			color = "[yellow]"
		}
		v.Message(fmt.Sprintf("[reset]  %-*s  %s%s", width, name, color, statuses[name]))
	}
}

func summaryString(cs stackdeploycfg.ChangeSummary) string {
	parts := []string{
		fmt.Sprintf("%d to add", cs.Add),
		fmt.Sprintf("%d to change", cs.Change),
		fmt.Sprintf("%d to destroy", cs.Remove),
	}
	if cs.Import > 0 {
		parts = append([]string{fmt.Sprintf("%d to import", cs.Import)}, parts...)
	}
	if cs.Forget > 0 {
		parts = append(parts, fmt.Sprintf("%d to forget", cs.Forget))
	}
	if cs.Defer > 0 {
		parts = append(parts, fmt.Sprintf("%d deferred", cs.Defer))
	}
	return strings.Join(parts, ", ") + "."
}

func appliedString(cs stackdeploycfg.ChangeSummary) string {
	parts := []string{
		fmt.Sprintf("%d added", cs.Add),
		fmt.Sprintf("%d changed", cs.Change),
		fmt.Sprintf("%d destroyed", cs.Remove),
	}
	if cs.Import > 0 {
		parts = append([]string{fmt.Sprintf("%d imported", cs.Import)}, parts...)
	}
	if cs.Forget > 0 {
		parts = append(parts, fmt.Sprintf("%d forgotten", cs.Forget))
	}
	return "Resources: " + strings.Join(parts, ", ") + "."
}

func summaryJSON(cs stackdeploycfg.ChangeSummary) map[string]int {
	return map[string]int{
		"total":  cs.Total,
		"add":    cs.Add,
		"change": cs.Change,
		"import": cs.Import,
		"remove": cs.Remove,
		"move":   cs.Move,
		"forget": cs.Forget,
		"defer":  cs.Defer,
	}
}

func ctyJSON(v cty.Value) []byte {
	v, _ = v.UnmarkDeep()
	src, err := ctyjson.Marshal(v, v.Type())
	if err != nil {
		return []byte("null")
	}
	return src
}

func (v *stacksCEView) Interrupted() {
	if v.json {
		v.emit("stacks_interrupted", "Interrupt received. Gracefully shutting down...", nil)
		return
	}
	v.Message("\n[reset][bold]Interrupt received.[reset]\nPlease wait for Terraform to exit or data loss may occur.\nGracefully shutting down...")
}

func (v *stacksCEView) FatalInterrupt() {
	if v.json {
		v.emit("stacks_fatal_interrupt", "Two interrupts received. Exiting immediately.", nil)
		return
	}
	v.meta.Streams.Eprintln("\nTwo interrupts received. Exiting immediately. Note that data loss may have occurred.")
}
