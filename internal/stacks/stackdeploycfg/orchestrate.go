// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stackdeploycfg

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// MaxReplans mirrors the precondition in HCP Terraform's default
// auto-approve rules: once a deployment has been re-planned this many times
// within a single run, no plan may be auto-approved, to avoid runaway
// re-plan/apply loops.
const MaxReplans = 5

// ChangeSummary counts the changes in a plan. It mirrors the
// ComponentInstanceChanges progress event from Terraform Core.
type ChangeSummary struct {
	Total, Add, Change, Import, Remove, Move, Forget, Defer int
}

// Accumulate adds other's counts to s.
func (s *ChangeSummary) Accumulate(other ChangeSummary) {
	s.Total += other.Total
	s.Add += other.Add
	s.Change += other.Change
	s.Import += other.Import
	s.Remove += other.Remove
	s.Move += other.Move
	s.Forget += other.Forget
	s.Defer += other.Defer
}

func (s ChangeSummary) value() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"total":  cty.NumberIntVal(int64(s.Total)),
		"add":    cty.NumberIntVal(int64(s.Add)),
		"change": cty.NumberIntVal(int64(s.Change)),
		"import": cty.NumberIntVal(int64(s.Import)),
		"remove": cty.NumberIntVal(int64(s.Remove)),
		"move":   cty.NumberIntVal(int64(s.Move)),
		"forget": cty.NumberIntVal(int64(s.Forget)),
		"defer":  cty.NumberIntVal(int64(s.Defer)),
	})
}

// PlanContext is the information about a completed plan operation that
// auto-approve rules can inspect through the "context" symbol.
type PlanContext struct {
	Deployment string

	// Mode is "normal", "refresh_only" or "destroy".
	Mode      string
	Applyable bool
	Success   bool
	Replans   int

	Changes          ChangeSummary
	ComponentChanges map[string]ChangeSummary

	Errors, Warnings []DiagSummary
}

// DiagSummary is the summary and detail of a diagnostic.
type DiagSummary struct {
	Summary, Detail string
}

var changesType = cty.Object(map[string]cty.Type{
	"total":  cty.Number,
	"add":    cty.Number,
	"change": cty.Number,
	"import": cty.Number,
	"remove": cty.Number,
	"move":   cty.Number,
	"forget": cty.Number,
	"defer":  cty.Number,
})

var diagType = cty.Object(map[string]cty.Type{
	"summary": cty.String,
	"detail":  cty.String,
})

type deploymentRef string

// deploymentType is a capsule type so that rules can compare deployments
// (context.plan.deployment == deployment.production) without being able to
// treat them as strings, matching HCP Terraform.
var deploymentType = cty.CapsuleWithOps("deployment", reflect.TypeOf(deploymentRef("")), &cty.CapsuleOps{
	GoString: func(val any) string {
		return string(*(val.(*deploymentRef)))
	},
	TypeGoString: func(reflect.Type) string {
		return "deployment"
	},
	RawEquals: func(a, b any) bool {
		return *(a.(*deploymentRef)) == *(b.(*deploymentRef))
	},
})

func deploymentVal(name string) cty.Value {
	ref := deploymentRef(name)
	return cty.CapsuleVal(deploymentType, &ref)
}

// ContextType is the type of the "context" symbol in auto-approve rules.
var ContextType = cty.Object(map[string]cty.Type{
	"operation": cty.String,
	"success":   cty.Bool,
	"plan": cty.Object(map[string]cty.Type{
		"mode":              cty.String,
		"applyable":         cty.Bool,
		"changes":           changesType,
		"component_changes": cty.Map(changesType),
		"replans":           cty.Number,
		"deployment":        deploymentType,
	}),
	"errors":   cty.Set(diagType),
	"warnings": cty.Set(diagType),
})

func (pc PlanContext) value() (cty.Value, error) {
	componentChanges := cty.MapValEmpty(changesType)
	if len(pc.ComponentChanges) > 0 {
		m := make(map[string]cty.Value, len(pc.ComponentChanges))
		for addr, cs := range pc.ComponentChanges {
			m[addr] = cs.value()
		}
		componentChanges = cty.MapVal(m)
	}
	diagSet := func(ds []DiagSummary) cty.Value {
		if len(ds) == 0 {
			return cty.SetValEmpty(diagType)
		}
		vals := make([]cty.Value, len(ds))
		for i, d := range ds {
			vals[i] = cty.ObjectVal(map[string]cty.Value{
				"summary": cty.StringVal(d.Summary),
				"detail":  cty.StringVal(d.Detail),
			})
		}
		return cty.SetVal(vals)
	}
	mode := cty.NullVal(cty.String)
	if pc.Mode != "" {
		mode = cty.StringVal(pc.Mode)
	}
	return convert.Convert(cty.ObjectVal(map[string]cty.Value{
		"operation": cty.StringVal("plan"),
		"success":   cty.BoolVal(pc.Success),
		"plan": cty.ObjectVal(map[string]cty.Value{
			"mode":              mode,
			"applyable":         cty.BoolVal(pc.Applyable),
			"changes":           pc.Changes.value(),
			"component_changes": componentChanges,
			"replans":           cty.NumberIntVal(int64(pc.Replans)),
			"deployment":        deploymentVal(pc.Deployment),
		}),
		"errors":   diagSet(pc.Errors),
		"warnings": diagSet(pc.Warnings),
	}), ContextType)
}

// RuleStatus is the outcome of evaluating one auto-approve rule.
type RuleStatus int

// Statuses are ordered by precedence when merging the results of the checks
// in a single rule.
const (
	StatusUnknown RuleStatus = iota
	StatusMatch
	StatusIgnore
	StatusError
	StatusAbort
)

func (s RuleStatus) merge(next RuleStatus) RuleStatus {
	if next > s {
		return next
	}
	return s
}

func (s RuleStatus) String() string {
	switch s {
	case StatusMatch:
		return "match"
	case StatusIgnore:
		return "ignore"
	case StatusError:
		return "error"
	case StatusAbort:
		return "abort"
	default:
		return "unknown"
	}
}

// RuleResult is the outcome of evaluating one rule.
type RuleResult struct {
	Name        string
	Description string
	Status      RuleStatus
	BuiltIn     bool

	// Reasons are the reason messages of the checks that did not pass.
	Reasons []string
}

// AutoApproveResult is the outcome of evaluating every auto-approve rule
// that applies to a plan.
type AutoApproveResult struct {
	Approved bool
	Rules    []RuleResult
}

// FailureReasons returns the reasons given by the checks that did not pass,
// prefixed by the name of their rule.
func (r AutoApproveResult) FailureReasons() []string {
	var ret []string
	for _, rule := range r.Rules {
		if rule.Status == StatusMatch {
			continue
		}
		for _, reason := range rule.Reasons {
			ret = append(ret, fmt.Sprintf("%s: %s", rule.Name, reason))
		}
	}
	return ret
}

// MatchedRules returns the names of the rules that approved the plan.
func (r AutoApproveResult) MatchedRules() []string {
	var ret []string
	for _, rule := range r.Rules {
		if rule.Status == StatusMatch {
			ret = append(ret, rule.Name)
		}
	}
	return ret
}

// EvaluateAutoApprove decides whether a plan can be applied without asking
// the operator, using the same rule-set semantics as HCP Terraform:
//
//   - Every check in a rule must pass for the rule to match.
//   - Any matching rule approves the plan...
//   - ...unless a built-in precondition check fails, which aborts.
//
// The built-in rules always apply. They approve any successful, applyable
// plan with no changes, and refuse to approve anything after MaxReplans re-plans.
func (c *Config) EvaluateAutoApprove(group *Group, pc PlanContext, locals cty.Value) (AutoApproveResult, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	var ret AutoApproveResult

	ctxVal, err := pc.value()
	if err != nil {
		return ret, diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Failed to build auto-approve context",
			Detail:   fmt.Sprintf("This is a bug in Terraform: %s.", err),
		})
	}

	deployments := make(map[string]cty.Value, len(c.Deployments))
	for name := range c.Deployments {
		deployments[name] = deploymentVal(name)
	}
	if locals == cty.NilVal {
		locals = cty.EmptyObjectVal
	}
	evalCtx := &hcl.EvalContext{
		Variables: map[string]cty.Value{
			"context":    ctxVal,
			"deployment": cty.ObjectVal(deployments),
			"local":      locals,
		},
		Functions: Functions,
	}

	builtins := builtinAutoApproveRules()
	rules := append(builtins, group.AutoApproveRules...)
	matches := 0
	aborted := false
	for i, rule := range rules {
		result := RuleResult{
			Name:    rule.Name,
			Status:  StatusUnknown,
			BuiltIn: i < len(builtins),
		}
		if rule.Description != nil {
			v, moreDiags := rule.Description.Value(evalCtx)
			diags = append(diags, moreDiags...)
			if !moreDiags.HasErrors() && v.IsKnown() && !v.IsNull() {
				if v, err := convert.Convert(v, cty.String); err == nil {
					result.Description = strings.TrimSpace(v.AsString())
				}
			}
		}
		for _, check := range rule.Checks {
			status, reason, moreDiags := evalCheck(check, evalCtx)
			diags = append(diags, moreDiags...)
			if status != StatusMatch && reason != "" {
				result.Reasons = append(result.Reasons, reason)
			}
			if rule.Preconditions {
				if status == StatusMatch {
					status = StatusIgnore
				} else {
					status = StatusAbort
				}
			}
			result.Status = result.Status.merge(status)
		}
		switch result.Status {
		case StatusMatch:
			matches++
		case StatusAbort:
			aborted = true
		}
		ret.Rules = append(ret.Rules, result)
	}
	ret.Approved = !aborted && matches > 0
	return ret, diags
}

func evalCheck(check *CheckRule, evalCtx *hcl.EvalContext) (RuleStatus, string, hcl.Diagnostics) {
	var diags hcl.Diagnostics

	reason := "This check failed, but has an invalid error message as described in the other accompanying messages."
	if v, moreDiags := check.Reason.Value(evalCtx); !moreDiags.HasErrors() {
		if v, err := convert.Convert(v, cty.String); err == nil && v.IsKnown() && !v.IsNull() {
			v, _ = v.Unmark()
			reason = strings.TrimSpace(v.AsString())
		}
	} else {
		diags = append(diags, moreDiags...)
	}

	cond, moreDiags := check.Condition.Value(evalCtx)
	diags = append(diags, moreDiags...)
	if moreDiags.HasErrors() {
		return StatusError, reason, diags
	}
	cond, err := convert.Convert(cond, cty.Bool)
	if err != nil || cond.IsNull() || !cond.IsKnown() {
		return StatusError, reason, diags.Append(&hcl.Diagnostic{
			Severity:    hcl.DiagError,
			Summary:     "Invalid condition result",
			Detail:      "Condition expression must return either true or false.",
			Subject:     check.Condition.Range().Ptr(),
			Expression:  check.Condition,
			EvalContext: evalCtx,
		})
	}
	cond, _ = cond.Unmark()
	if cond.True() {
		return StatusMatch, "", diags
	}
	return StatusIgnore, reason, diags
}

// HCP Terraform's default auto-approve rule set.
func builtinAutoApproveRules() []*AutoApproveRule {
	return []*AutoApproveRule{
		{
			Name:          "preconditions",
			Preconditions: true,
			Checks: []*CheckRule{
				{
					Condition: mustExpr(`context.operation == "plan"`),
					Reason:    mustExpr(`"Auto-approve is only valid for plan operations."`),
				},
				{
					Condition: mustExpr(`context.success == true`),
					Reason:    mustExpr(`"Auto-approve requires a successful plan operation."`),
				},
				{
					Condition: mustExpr(fmt.Sprintf(`context.plan.replans < %d`, MaxReplans)),
					Reason:    mustExpr(fmt.Sprintf(`"Replan limit of %d reached, auto-approve disabled."`, MaxReplans)),
				},
				{
					Condition: mustExpr(`context.plan.applyable`),
					Reason:    mustExpr(`"Cannot approve an unapplyable plan."`),
				},
			},
		},
		{
			Name: "empty_plan",
			Checks: []*CheckRule{
				{
					Condition: mustExpr(`context.plan.changes.total == 0`),
					Reason:    mustExpr(`"Plan has ${context.plan.changes.total} changes."`),
				},
			},
		},
	}
}

func mustExpr(src string) hcl.Expression {
	expr, diags := hclsyntax.ParseExpression([]byte(src), "", hcl.InitialPos)
	if diags.HasErrors() {
		panic(diags.Error())
	}
	return expr
}
