// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"context"
	"fmt"
	"sort"

	"github.com/zclconf/go-cty/cty"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/command/jsonformat"
	"github.com/hashicorp/terraform/internal/command/jsonplan"
	"github.com/hashicorp/terraform/internal/command/jsonprovider"
	"github.com/hashicorp/terraform/internal/configs"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/providers"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/states"
)

// RenderedPlan is a deployment plan converted into the JSON plan
// representation that Terraform's plan renderer uses for workspace plans.
type RenderedPlan struct {
	// Plan is the whole deployment as a single plan, with each resource
	// and action address prefixed by the address of the component instance
	// it belongs to.
	Plan jsonformat.Plan

	// Components describes each component instance in the plan, in address
	// order, like HCP Terraform's plan view.
	Components []*RenderedComponent

	// InputChanges describes the deployment's input variables.
	InputChanges map[string]jsonplan.Change
}

// RenderedComponent is the part of a deployment plan that belongs to a
// single component instance.
type RenderedComponent struct {
	Addr string

	// Action is the change to the component instance itself: Create for a
	// new instance, Delete or Forget for one that is being removed, and
	// NoOp otherwise.
	Action plans.Action

	// Complete is false if Terraform expects another plan to be needed for
	// this component instance, for example because changes were deferred.
	Complete bool

	Changes stackdeploycfg.ChangeSummary

	// Plan holds the changes for this component instance, with addresses
	// relative to the component's root module. It shares ProviderSchemas
	// with the whole-deployment plan.
	Plan jsonformat.Plan

	// DeferredActions are action invocations that were deferred, which
	// Terraform's plan renderer doesn't include.
	DeferredActions []jsonplan.DeferredActionInvocation
}

// ActionCount returns the number of actions the component instance's plan
// will invoke.
func (c *RenderedComponent) ActionCount() int {
	return len(c.Plan.ActionInvocations)
}

// RenderablePlan converts the change descriptions emitted for a deployment
// plan into a RenderedPlan.
func (p *Prepared) RenderablePlan(ctx context.Context, descs []*stacks.PlannedChange_ChangeDescription) (*RenderedPlan, error) {
	schemas, err := p.ProviderSchemas(ctx)
	if err != nil {
		return nil, err
	}
	emptyPlan := func() jsonformat.Plan {
		return jsonformat.Plan{
			PlanFormatVersion:     jsonplan.FormatVersion,
			ProviderFormatVersion: jsonprovider.FormatVersion,
		}
	}
	ret := &RenderedPlan{Plan: emptyPlan()}
	ret.Plan.ProviderSchemas = jsonprovider.MarshalForRenderer(schemas)

	type componentChanges struct {
		*RenderedComponent
		resources       []*plans.ResourceInstanceChangeSrc
		deferred        []*plans.DeferredResourceInstanceChangeSrc
		actions         []*plans.ActionInvocationInstanceSrc
		deferredActions []*plans.DeferredActionInvocationSrc
	}
	byComponent := make(map[string]*componentChanges)
	component := func(addr string) *componentChanges {
		c, ok := byComponent[addr]
		if !ok {
			c = &componentChanges{
				RenderedComponent: &RenderedComponent{
					Addr:     addr,
					Action:   plans.NoOp,
					Complete: true,
				},
			}
			c.Plan = emptyPlan()
			c.Plan.ProviderSchemas = ret.Plan.ProviderSchemas
			byComponent[addr] = c
		}
		return c
	}
	outputs := &plans.ChangesSrc{}
	inputs := &plans.ChangesSrc{}

	for _, desc := range descs {
		switch desc := desc.Description.(type) {
		case *stacks.PlannedChange_ChangeDescription_ComponentInstancePlanned:
			ci := desc.ComponentInstancePlanned
			c := component(ci.Addr.ComponentInstanceAddr)
			c.Complete = ci.PlanComplete
			if action, err := actionFromProto(ci.Actions); err == nil {
				c.Action = action
			}
		case *stacks.PlannedChange_ChangeDescription_ResourceInstancePlanned:
			rc, err := resourceChangeFromProto(desc.ResourceInstancePlanned)
			if err != nil {
				return nil, err
			}
			c := component(desc.ResourceInstancePlanned.Addr.ComponentInstanceAddr)
			c.resources = append(c.resources, rc)
		case *stacks.PlannedChange_ChangeDescription_ResourceInstanceDeferred:
			ri := desc.ResourceInstanceDeferred.ResourceInstance
			rc, err := resourceChangeFromProto(ri)
			if err != nil {
				return nil, err
			}
			c := component(ri.Addr.ComponentInstanceAddr)
			c.deferred = append(c.deferred, &plans.DeferredResourceInstanceChangeSrc{
				DeferredReason: deferredReasonFromProto(desc.ResourceInstanceDeferred.Deferred),
				ChangeSrc:      rc,
			})
		case *stacks.PlannedChange_ChangeDescription_ActionInvocationPlanned:
			ai, err := actionInvocationFromProto(desc.ActionInvocationPlanned)
			if err != nil {
				return nil, err
			}
			c := component(desc.ActionInvocationPlanned.Addr.ComponentInstanceAddr)
			c.actions = append(c.actions, ai)
		case *stacks.PlannedChange_ChangeDescription_ActionInvocationDeferred:
			deferred := desc.ActionInvocationDeferred
			ai, err := actionInvocationFromProto(deferred.ActionInvocation)
			if err != nil {
				return nil, err
			}
			c := component(deferred.ActionInvocation.Addr.ComponentInstanceAddr)
			c.deferredActions = append(c.deferredActions, &plans.DeferredActionInvocationSrc{
				DeferredReason:              deferredReasonFromProto(deferred.Deferred),
				ActionInvocationInstanceSrc: ai,
			})
		case *stacks.PlannedChange_ChangeDescription_OutputValuePlanned:
			o := desc.OutputValuePlanned
			oc, err := valueChangeFromProto(o.Name, o.Actions, o.Values)
			if err != nil {
				return nil, err
			}
			outputs.Outputs = append(outputs.Outputs, oc)
		case *stacks.PlannedChange_ChangeDescription_InputVariablePlanned:
			iv := desc.InputVariablePlanned
			ic, err := valueChangeFromProto(iv.Name, iv.Actions, iv.Values)
			if err != nil {
				return nil, err
			}
			inputs.Outputs = append(inputs.Outputs, ic)
		}
	}

	counts := summarizeComponents(descs)
	for addr, c := range byComponent {
		c.Changes = counts[addr]

		c.Plan.ResourceChanges, err = jsonplan.MarshalResourceChanges(c.resources, schemas)
		if err != nil {
			return nil, fmt.Errorf("rendering changes for %s: %w", addr, err)
		}
		if len(c.deferred) > 0 {
			c.Plan.DeferredChanges, err = jsonplan.MarshalDeferredResourceChanges(c.deferred, schemas)
			if err != nil {
				return nil, fmt.Errorf("rendering deferred changes for %s: %w", addr, err)
			}
		}
		if len(c.actions) > 0 {
			c.Plan.ActionInvocations, err = jsonplan.MarshalActionInvocations(c.actions, schemas)
			if err != nil {
				return nil, fmt.Errorf("rendering action invocations for %s: %w", addr, err)
			}
		}
		if len(c.deferredActions) > 0 {
			c.DeferredActions, err = jsonplan.MarshalDeferredActionInvocations(c.deferredActions, schemas)
			if err != nil {
				return nil, fmt.Errorf("rendering deferred action invocations for %s: %w", addr, err)
			}
		}
		ret.Components = append(ret.Components, c.RenderedComponent)

		for _, rc := range c.Plan.ResourceChanges {
			ret.Plan.ResourceChanges = append(ret.Plan.ResourceChanges, prefixResourceChange(addr, rc))
		}
		for _, dc := range c.Plan.DeferredChanges {
			dc.ResourceChange = prefixResourceChange(addr, dc.ResourceChange)
			ret.Plan.DeferredChanges = append(ret.Plan.DeferredChanges, dc)
		}
		for _, ai := range c.Plan.ActionInvocations {
			ret.Plan.ActionInvocations = append(ret.Plan.ActionInvocations, prefixActionInvocation(addr, ai))
		}
	}
	sort.Slice(ret.Components, func(i, j int) bool {
		return ret.Components[i].Addr < ret.Components[j].Addr
	})
	sort.SliceStable(ret.Plan.ResourceChanges, func(i, j int) bool {
		return ret.Plan.ResourceChanges[i].Address < ret.Plan.ResourceChanges[j].Address
	})
	sort.SliceStable(ret.Plan.DeferredChanges, func(i, j int) bool {
		return ret.Plan.DeferredChanges[i].ResourceChange.Address < ret.Plan.DeferredChanges[j].ResourceChange.Address
	})

	ret.Plan.OutputChanges, err = jsonplan.MarshalOutputChanges(outputs)
	if err != nil {
		return nil, err
	}
	ret.InputChanges, err = jsonplan.MarshalOutputChanges(inputs)
	if err != nil {
		return nil, err
	}
	return ret, nil
}

func prefixResourceChange(componentAddr string, rc jsonplan.ResourceChange) jsonplan.ResourceChange {
	rc.Address = componentAddr + "." + rc.Address
	if rc.PreviousAddress != "" {
		rc.PreviousAddress = componentAddr + "." + rc.PreviousAddress
	}
	if rc.ModuleAddress != "" {
		rc.ModuleAddress = componentAddr + "." + rc.ModuleAddress
	}
	return rc
}

func prefixActionInvocation(componentAddr string, ai jsonplan.ActionInvocation) jsonplan.ActionInvocation {
	ai.Address = componentAddr + "." + ai.Address
	if t := ai.LifecycleActionTrigger; t != nil {
		prefixed := *t
		prefixed.TriggeringResourceAddress = componentAddr + "." + t.TriggeringResourceAddress
		ai.LifecycleActionTrigger = &prefixed
	}
	if t := ai.InvokeActionTrigger; t != nil && t.CallingResourceAddress != "" {
		prefixed := *t
		prefixed.CallingResourceAddress = componentAddr + "." + t.CallingResourceAddress
		ai.InvokeActionTrigger = &prefixed
	}
	return ai
}

func actionInvocationFromProto(ai *stacks.PlannedChange_ActionInvocationInstance) (*plans.ActionInvocationInstanceSrc, error) {
	if ai == nil || ai.Addr == nil {
		return nil, fmt.Errorf("action invocation has no address")
	}
	addr, diags := addrs.ParseAbsActionInstanceStr(ai.Addr.ActionInvocationInstanceAddr)
	if diags.HasErrors() {
		return nil, fmt.Errorf("invalid action invocation address %q: %w", ai.Addr.ActionInvocationInstanceAddr, diags.Err())
	}
	provider, diags := addrs.ParseProviderSourceString(ai.ProviderAddr)
	if diags.HasErrors() {
		return nil, fmt.Errorf("invalid provider address %q: %w", ai.ProviderAddr, diags.Err())
	}
	ret := &plans.ActionInvocationInstanceSrc{
		Addr:         addr,
		ProviderAddr: addrs.AbsProviderConfig{Module: addrs.RootModule, Provider: provider},
	}
	if ai.ConfigValue != nil {
		ret.ConfigValue = plans.DynamicValue(ai.ConfigValue.Msgpack)
		ret.SensitiveConfigPaths = pathsFromProto(ai.ConfigValue.Sensitive)
	}
	switch trigger := ai.ActionTrigger.(type) {
	case *stacks.PlannedChange_ActionInvocationInstance_ResourceActionTrigger:
		t := trigger.ResourceActionTrigger
		resourceAddr, diags := addrs.ParseAbsResourceInstanceStr(t.TriggeringResourceAddress.GetResourceInstanceAddr())
		if diags.HasErrors() {
			return nil, fmt.Errorf("invalid triggering resource address %q: %w", t.TriggeringResourceAddress.GetResourceInstanceAddr(), diags.Err())
		}
		event, err := actionTriggerEventFromProto(t.TriggerEvent)
		if err != nil {
			return nil, err
		}
		ret.ActionTrigger = &plans.ResourceActionTrigger{
			TriggeringResourceAddr:  resourceAddr,
			ActionTriggerEvent:      event,
			ActionTriggerBlockIndex: int(t.ActionTriggerBlockIndex),
			ActionsListIndex:        int(t.ActionsListIndex),
		}
	default:
		ret.ActionTrigger = &plans.InvokeActionTrigger{}
	}
	return ret, nil
}

func actionTriggerEventFromProto(event stacks.PlannedChange_ActionTriggerEvent) (configs.ActionTriggerEvent, error) {
	for _, want := range []configs.ActionTriggerEvent{
		configs.BeforeCreate, configs.AfterCreate, configs.BeforeUpdate,
		configs.AfterUpdate, configs.BeforeDestroy, configs.AfterDestroy,
		configs.Invoke,
	} {
		if got, err := stacks.ActionTriggerEventForPlannedChange(want); err == nil && got == event {
			return want, nil
		}
	}
	return 0, fmt.Errorf("unsupported action trigger event %s", event)
}

func resourceChangeFromProto(ri *stacks.PlannedChange_ResourceInstance) (*plans.ResourceInstanceChangeSrc, error) {
	addr, diags := addrs.ParseAbsResourceInstanceStr(ri.Addr.ResourceInstanceAddr)
	if diags.HasErrors() {
		return nil, fmt.Errorf("invalid resource instance address %q: %w", ri.Addr.ResourceInstanceAddr, diags.Err())
	}
	provider, diags := addrs.ParseProviderSourceString(ri.ProviderAddr)
	if diags.HasErrors() {
		return nil, fmt.Errorf("invalid provider address %q: %w", ri.ProviderAddr, diags.Err())
	}
	action, err := actionFromProto(ri.Actions)
	if err != nil {
		return nil, err
	}

	ret := &plans.ResourceInstanceChangeSrc{
		Addr:         addr,
		PrevRunAddr:  addr,
		DeposedKey:   states.DeposedKey(ri.Addr.DeposedKey),
		ProviderAddr: addrs.AbsProviderConfig{Module: addrs.RootModule, Provider: provider},
		ActionReason: actionReasonFromString(ri.ActionReason),
		ChangeSrc: plans.ChangeSrc{
			Action: action,
		},
	}
	if ri.Values != nil {
		if ri.Values.Old != nil && len(ri.Values.Old.Msgpack) > 0 {
			ret.Before = plans.DynamicValue(ri.Values.Old.Msgpack)
			ret.BeforeSensitivePaths = pathsFromProto(ri.Values.Old.Sensitive)
		}
		if ri.Values.New != nil && len(ri.Values.New.Msgpack) > 0 {
			ret.After = plans.DynamicValue(ri.Values.New.Msgpack)
			ret.AfterSensitivePaths = pathsFromProto(ri.Values.New.Sensitive)
		}
	}
	if ri.Moved != nil && ri.Moved.PrevAddr != nil {
		prev, diags := addrs.ParseAbsResourceInstanceStr(ri.Moved.PrevAddr.ResourceInstanceAddr)
		if !diags.HasErrors() {
			ret.PrevRunAddr = prev
		}
	}
	if ri.Imported != nil {
		ret.Importing = &plans.ImportingSrc{
			ID:      ri.Imported.ImportId,
			Unknown: ri.Imported.Unknown,
		}
		ret.GeneratedConfig = ri.Imported.GeneratedConfig
	}
	if len(ri.ReplacePaths) > 0 {
		ret.RequiredReplace = cty.NewPathSet()
	}
	for _, path := range ri.ReplacePaths {
		ret.RequiredReplace.Add(pathFromProto(path))
	}
	return ret, nil
}

func valueChangeFromProto(name string, actions []stacks.ChangeType, values *stacks.DynamicValueChange) (*plans.OutputChangeSrc, error) {
	action, err := actionFromProto(actions)
	if err != nil {
		return nil, err
	}
	ret := &plans.OutputChangeSrc{
		Addr:      addrs.OutputValue{Name: name}.Absolute(addrs.RootModuleInstance),
		ChangeSrc: plans.ChangeSrc{Action: action},
	}
	if values != nil {
		if values.Old != nil {
			ret.Before = plans.DynamicValue(values.Old.Msgpack)
			ret.Sensitive = ret.Sensitive || len(values.Old.Sensitive) > 0
		}
		if values.New != nil {
			ret.After = plans.DynamicValue(values.New.Msgpack)
			ret.Sensitive = ret.Sensitive || len(values.New.Sensitive) > 0
		}
	}
	if len(ret.Before) == 0 {
		ret.Before, _ = plans.NewDynamicValue(cty.NullVal(cty.DynamicPseudoType), cty.DynamicPseudoType)
	}
	if len(ret.After) == 0 {
		ret.After, _ = plans.NewDynamicValue(cty.NullVal(cty.DynamicPseudoType), cty.DynamicPseudoType)
	}
	return ret, nil
}

func actionFromProto(types []stacks.ChangeType) (plans.Action, error) {
	key := make([]stacks.ChangeType, len(types))
	copy(key, types)
	for _, action := range []plans.Action{
		plans.NoOp, plans.Create, plans.Read, plans.Update, plans.Delete,
		plans.DeleteThenCreate, plans.CreateThenDelete, plans.Forget,
		plans.ForgetThenCreate, plans.CreateThenForget,
	} {
		want, _ := stacks.ChangeTypesForPlanAction(action)
		if equalChangeTypes(want, key) {
			return action, nil
		}
	}
	return plans.NoOp, fmt.Errorf("unsupported change types %v", types)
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

var actionReasonsByName = func() map[string]plans.ResourceInstanceChangeActionReason {
	ret := make(map[string]plans.ResourceInstanceChangeActionReason)
	for _, r := range []plans.ResourceInstanceChangeActionReason{
		plans.ResourceInstanceChangeNoReason,
		plans.ResourceInstanceReplaceBecauseTainted,
		plans.ResourceInstanceReplaceByRequest,
		plans.ResourceInstanceReplaceByTriggers,
		plans.ResourceInstanceReplaceBecauseCannotUpdate,
		plans.ResourceInstanceDeleteBecauseNoResourceConfig,
		plans.ResourceInstanceDeleteBecauseWrongRepetition,
		plans.ResourceInstanceDeleteBecauseCountIndex,
		plans.ResourceInstanceDeleteBecauseEachKey,
		plans.ResourceInstanceDeleteBecauseNoModule,
		plans.ResourceInstanceDeleteBecauseNoMoveTarget,
		plans.ResourceInstanceReadBecauseConfigUnknown,
		plans.ResourceInstanceReadBecauseDependencyPending,
		plans.ResourceInstanceReadBecauseCheckNested,
	} {
		ret[r.String()] = r
	}
	return ret
}()

func actionReasonFromString(s string) plans.ResourceInstanceChangeActionReason {
	return actionReasonsByName[s]
}

func deferredReasonFromProto(d *stacks.Deferred) providers.DeferredReason {
	if d == nil {
		return providers.DeferredReasonInvalid
	}
	switch d.Reason {
	case stacks.Deferred_INSTANCE_COUNT_UNKNOWN:
		return providers.DeferredReasonInstanceCountUnknown
	case stacks.Deferred_RESOURCE_CONFIG_UNKNOWN:
		return providers.DeferredReasonResourceConfigUnknown
	case stacks.Deferred_PROVIDER_CONFIG_UNKNOWN:
		return providers.DeferredReasonProviderConfigUnknown
	case stacks.Deferred_ABSENT_PREREQ:
		return providers.DeferredReasonAbsentPrereq
	case stacks.Deferred_DEFERRED_PREREQ:
		return providers.DeferredReasonDeferredPrereq
	default:
		return providers.DeferredReasonInvalid
	}
}

func pathsFromProto(paths []*stacks.AttributePath) []cty.Path {
	if len(paths) == 0 {
		return nil
	}
	ret := make([]cty.Path, len(paths))
	for i, p := range paths {
		ret[i] = pathFromProto(p)
	}
	return ret
}

func pathFromProto(p *stacks.AttributePath) cty.Path {
	var ret cty.Path
	for _, step := range p.Steps {
		switch sel := step.Selector.(type) {
		case *stacks.AttributePath_Step_AttributeName:
			ret = ret.GetAttr(sel.AttributeName)
		case *stacks.AttributePath_Step_ElementKeyString:
			ret = ret.Index(cty.StringVal(sel.ElementKeyString))
		case *stacks.AttributePath_Step_ElementKeyInt:
			ret = ret.Index(cty.NumberIntVal(sel.ElementKeyInt))
		}
	}
	return ret
}
