// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/hashicorp/terraform/internal/command/arguments"
	"github.com/hashicorp/terraform/internal/configs"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/stacksce"
	"github.com/hashicorp/terraform/internal/terraform"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// just a quick selection of flags that don't have any meaning in stacks CE atm
func stacksCEUnsupported(op *arguments.Operation, state *arguments.State, policyPaths []string, generateConfig string) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics
	if op != nil {
		if len(op.Targets) > 0 || len(op.ActionTargets) > 0 {
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Unsupport plan flag for stack runtime",
				"The -target option is not supported for stacks",
			))
		}
		if len(op.ForceReplace) > 0 {
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Unsupport plan flag for stack runtime",
				"The -replace option is not supported for stacks",
			))
		}
		if !op.Refresh {
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Unsupport plan flag for stack runtime",
				"The -refresh=false option is not supported for stacks",
			))
		}
	}
	if state != nil && (state.StatePath != "" || state.StateOutPath != "" || state.BackupPath != "") {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Unsupport plan flag for stack runtime",
			"The -state option is not supported for stacks",
		))
	}
	if len(policyPaths) > 0 {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Unsupport plan flag for stack runtime",
			"The -policy option is not supported for stacks",
		))
	}
	if generateConfig != "" {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Unsupport plan flag for stack runtime",
			"The -generate-config-out option is not supported for stacks",
		))
	}
	return diags
}

// stacksCERunner prepares everything needed to plan or apply the stack
func (m *Meta) stacksCERunner(ctx context.Context, view *stacksCEView, rawVars map[string]arguments.UnparsedVariableValue) (*stacksce.Runner, func(), tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics

	deployCfg, hclDiags := stackdeploycfg.LoadDir(".")
	diags = diags.Append(hclDiags)
	if diags.HasErrors() {
		return nil, nil, diags
	}

	session, err := stacksce.NewSession(ctx)
	if err != nil {
		return nil, nil, diags.Append(err)
	}
	prepared, moreDiags := session.Prepare(ctx)
	diags = diags.Append(moreDiags)
	if moreDiags.HasErrors() {
		session.Close(ctx)
		return nil, nil, diags
	}
	cleanup := func() {
		prepared.Close(ctx)
		session.Close(ctx)
	}

	cliVars, moreDiags := stacksCECLIVars(rawVars, prepared.InputVariables())
	diags = diags.Append(moreDiags)
	if moreDiags.HasErrors() {
		cleanup()
		return nil, nil, diags
	}

	runner := &stacksce.Runner{
		Prepared: prepared,
		Deploy:   deployCfg,
		UI:       view,
		CLIVars:  cliVars,
		Mode:     stacks.PlanMode_NORMAL,
	}
	diags = diags.Append(runner.Init())
	if diags.HasErrors() {
		cleanup()
		return nil, nil, diags
	}
	diags = diags.Append(stacksCEUndeclaredDeploymentsWarning(deployCfg))
	return runner, cleanup, diags
}

// stacksCEUndeclaredDeploymentsWarning warns about deployments that were
// removed from the deployment configuration while they still had resources.
// HCPT would destroy them, but for the prototype we will leave them alone.
func stacksCEUndeclaredDeploymentsWarning(deployCfg *stackdeploycfg.Config) tfdiags.Diagnostics {
	var diags tfdiags.Diagnostics
	undeclared, err := stacksce.UndeclaredDeployments(func(name string) bool {
		_, ok := deployCfg.Deployments[name]
		return ok
	})
	if err != nil {
		return diags.Append(tfdiags.Sourceless(tfdiags.Warning, "Failed to check for removed deployments", err.Error()))
	}
	if len(undeclared) == 0 {
		return diags
	}
	var list strings.Builder
	for _, d := range undeclared {
		fmt.Fprintf(&list, "\n  - %s (%d resource instance(s))", d.Name, d.Resources)
	}
	return diags.Append(tfdiags.Sourceless(
		tfdiags.Warning,
		"Removed deployments still have resources",
		fmt.Sprintf("These deployments are no longer declared in the deployment configuration, but their state still has resources:%s\n\nHCP Terraform destroys a deployment when its deployment block is removed, but Terraform doesn't when running a stack locally, so this infrastructure still exists. To destroy a deployment, add its deployment block back with destroy = true, run \"terraform apply\", and then remove the block. To stop tracking it without destroying anything, delete its directory under %s.", list.String(), stacksce.StateRootDir),
	))
}

// We probably wouldn't want to do exactly this with a real implementation, but to give us some easier ways
// to input values to a deployment we collect -var, -var-file and TF_VAR_ values as well.
//
// We'd probably need to define another "store" available to deployments that is better suited for reading
// environment variables :P
func stacksCECLIVars(raw map[string]arguments.UnparsedVariableValue, decls map[string]stackdeploycfg.InputVariable) (map[string]stackdeploycfg.InputValue, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics

	ret := make(map[string]stackdeploycfg.InputValue)
	for name, unparsed := range raw {
		// The RPC API doesn't report input variable types, so we can't choose
		// a parsing mode the way the module runtime does. We try HCL syntax
		// first and fall back to a literal string.
		iv, parseDiags := unparsed.ParseVariableValue(configs.VariableParseHCL)
		if parseDiags.HasErrors() {
			iv, parseDiags = unparsed.ParseVariableValue(configs.VariableParseLiteral)
		}
		if parseDiags.HasErrors() {
			diags = diags.Append(parseDiags)
			continue
		}
		if _, declared := decls[name]; !declared {
			if iv.SourceType == terraform.ValueFromEnvVar {
				continue
			}
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Value for undeclared variable",
				fmt.Sprintf("The root stack configuration does not declare an input variable named %q.", name),
			))
			continue
		}
		rng := hcl.Range{Filename: "<value for var." + name + ">"}
		if iv.SourceRange.Filename != "" {
			rng = iv.SourceRange.ToHCL()
		}
		ret[name] = stackdeploycfg.InputValue{Value: iv.Value, Range: rng}
	}
	return ret, diags
}

func stacksCEPlanMode(mode plans.Mode) stacks.PlanMode {
	switch mode {
	case plans.DestroyMode:
		return stacks.PlanMode_DESTROY
	case plans.RefreshOnlyMode:
		return stacks.PlanMode_REFRESH_ONLY
	default:
		return stacks.PlanMode_NORMAL
	}
}

// stacksCEHandleInterrupts handles interrupts (Ctrl+C) while a stack is
// being planned or applied, in the same way as for a workspace.
func (m *Meta) stacksCEHandleInterrupts(ctx context.Context, view *stacksCEView, runner *stacksce.Runner) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	if m.ShutdownCh == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-m.ShutdownCh:
		case <-done:
			return
		}
		view.Interrupted()
		if err := runner.Stop(context.WithoutCancel(ctx)); err != nil {
			log.Printf("[ERROR] failed to stop the stack operation: %s", err)
		}

		select {
		case <-m.ShutdownCh:
		case <-done:
			return
		}
		view.FatalInterrupt()
		cancel()
	}()
	return ctx, func() {
		close(done)
		cancel()
	}
}
