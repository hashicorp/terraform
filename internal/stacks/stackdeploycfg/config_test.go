// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stackdeploycfg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"
)

func TestLoadSource_unsupportedBlocks(t *testing.T) {
	src := `
identity_token "aws" {
  audience = ["aws.workload.identity"]
}

store "varset" "creds" {
  id       = "varset-abc"
  category = "terraform"
}

upstream_input "network" {
  type   = "stack"
  source = "app.terraform.io/org/project/network"
}

publish_output "vpc_id" {
  value = deployment.prod.vpc_id
}

orchestrate "replan" "ignored" {
  check {
    condition = context.plan.changes.total > 0
    reason    = "changes"
  }
}

deployment "prod" {
  migrate = true
}
`
	_, diags := LoadSource(".", "main.tfdeploy.hcl", []byte(src))

	var errs, warns []string
	for _, diag := range diags {
		switch diag.Severity {
		case hcl.DiagError:
			errs = append(errs, diag.Summary)
		case hcl.DiagWarning:
			warns = append(warns, diag.Summary)
		}
	}
	wantErrs := []string{
		"Unsupported block type: identity_token blocks require HCP Terraform",
		"Unsupported block type: varset stores require HCP Terraform",
		"Unsupported block type: upstream_input blocks require HCP Terraform",
		"Unsupported block type: publish_output blocks require HCP Terraform",
	}
	wantWarns := []string{
		"Orchestrate replan rules are deprecated",
		"The migrate attribute is ignored",
	}
	if diff := cmp.Diff(wantErrs, errs); diff != "" {
		t.Errorf("wrong errors (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantWarns, warns); diff != "" {
		t.Errorf("wrong warnings (-want +got):\n%s", diff)
	}
}

func TestLoadDir_inputsLocalsAndStores(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "deployments.tfdeploy.hcl", `
locals {
  region = "us-east-1"
  name   = "app-${local.region}"
}

store "tfvars" "shared" {
  path = "vars/shared.tfvars"
}

deployment "dev" {
  inputs = {
    name     = local.name
    replicas = store.tfvars.shared.replicas
    tags     = merge({ env = "dev" }, store.tfvars.shared.tags)
  }
}

deployment "prod" {
  destroy = true
}
`)
	writeFile(t, dir, filepath.Join("vars", "shared.tfvars"), `
replicas = 3
tags     = { team = "core" }
`)

	cfg, diags := LoadDir(dir)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	if diff := cmp.Diff([]string{"dev", "prod"}, cfg.DeploymentOrder); diff != "" {
		t.Errorf("wrong deployment order (-want +got):\n%s", diff)
	}
	if !cfg.Deployments["prod"].Destroy {
		t.Error("prod deployment should be marked for destroy")
	}

	locals, diags := cfg.EvaluateLocals()
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	stores, diags := cfg.LoadStores(locals)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	inputs, diags := cfg.DeploymentInputs("dev", locals, stores, nil)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	got := make(map[string]cty.Value, len(inputs))
	for name, iv := range inputs {
		got[name] = iv.Value
	}
	want := map[string]cty.Value{
		"name":     cty.StringVal("app-us-east-1"),
		"replicas": cty.NumberIntVal(3),
		"tags": cty.ObjectVal(map[string]cty.Value{
			"env":  cty.StringVal("dev"),
			"team": cty.StringVal("core"),
		}),
	}
	if diff := cmp.Diff(want, got, cmp.Comparer(cty.Value.RawEquals)); diff != "" {
		t.Errorf("wrong inputs (-want +got):\n%s", diff)
	}
}

func TestLoadSource_storePathEscapesDir(t *testing.T) {
	cfg, diags := LoadSource(t.TempDir(), "main.tfdeploy.hcl", []byte(`
store "tfvars" "outside" {
  path = "../secrets.tfvars"
}
deployment "a" {}
`))
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	_, diags = cfg.LoadStores(cty.EmptyObjectVal)
	if !diags.HasErrors() || !strings.Contains(diags.Error(), "Invalid path for tfvars store") {
		t.Fatalf("expected invalid path error, got: %s", diags.Error())
	}
}

func TestResolvedGroups(t *testing.T) {
	cfg, diags := LoadSource(".", "main.tfdeploy.hcl", []byte(`
deployment_auto_approve "no_destroy" {
  check {
    condition = context.plan.changes.remove == 0
    reason    = "Plan removes ${context.plan.changes.remove} resources."
  }
}

deployment_group "canary" {
  auto_approve_checks = [deployment_auto_approve.no_destroy]
  eager_plan          = "off"
  failure_tolerance   = 1
}

deployment "a" {
  deployment_group = deployment_group.canary
}
deployment "b" {}
deployment "c" {
  deployment_group = deployment_group.canary
}
`))
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	groups := cfg.ResolvedGroups()
	if len(groups) != 2 {
		t.Fatalf("expected 2 groups, got %d", len(groups))
	}
	canary, def := groups[0], groups[1]
	if canary.Name != "canary" || canary.Implicit || canary.EagerPlan {
		t.Errorf("unexpected canary group: %#v", canary)
	}
	if diff := cmp.Diff([]string{"a", "c"}, canary.Deployments); diff != "" {
		t.Errorf("wrong canary members (-want +got):\n%s", diff)
	}
	if canary.FailureTolerance == nil || *canary.FailureTolerance != 1 {
		t.Errorf("wrong failure tolerance: %v", canary.FailureTolerance)
	}
	if len(canary.AutoApproveRules) != 1 || canary.AutoApproveRules[0].Name != "no_destroy" {
		t.Errorf("wrong auto-approve rules: %#v", canary.AutoApproveRules)
	}
	if def.Name != "b_default" || !def.Implicit || !def.EagerPlan {
		t.Errorf("unexpected default group: %#v", def)
	}
}

func TestLoadSource_undeclaredGroup(t *testing.T) {
	_, diags := LoadSource(".", "main.tfdeploy.hcl", []byte(`
deployment "a" {
  deployment_group = deployment_group.missing
}
`))
	if !diags.HasErrors() || !strings.Contains(diags.Error(), `no deployment_group block named "missing"`) {
		t.Fatalf("expected undeclared group error, got: %s", diags.Error())
	}
}

func TestEvaluateAutoApprove(t *testing.T) {
	cfg, diags := LoadSource(".", "main.tfdeploy.hcl", []byte(`
deployment_auto_approve "no_destroy" {
  check {
    condition = context.plan.changes.remove == 0
    reason    = "Plan removes ${context.plan.changes.remove} resources."
  }
}
deployment_auto_approve "dev_only" {
  check {
    condition = context.plan.deployment == deployment.dev
    reason    = "Only dev is auto-approved."
  }
}
deployment_group "g" {
  auto_approve_checks = [deployment_auto_approve.no_destroy, deployment_auto_approve.dev_only]
}
deployment "dev" {
  deployment_group = deployment_group.g
}
deployment "prod" {}
`))
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}
	groups := cfg.ResolvedGroups()
	custom, def := groups[0], groups[1]

	tests := map[string]struct {
		group    *Group
		ctx      PlanContext
		approved bool
		matched  []string
	}{
		"empty plan is always approved": {
			group:    def,
			ctx:      PlanContext{Deployment: "prod", Mode: "normal", Applyable: true, Success: true},
			approved: true,
			matched:  []string{"empty_plan"},
		},
		"non-empty plan without custom rules needs approval": {
			group: def,
			ctx: PlanContext{Deployment: "prod", Mode: "normal", Applyable: true, Success: true,
				Changes: ChangeSummary{Total: 2, Add: 2}},
			approved: false,
		},
		"custom rule approves": {
			group: custom,
			ctx: PlanContext{Deployment: "dev", Mode: "normal", Applyable: true, Success: true,
				Changes: ChangeSummary{Total: 2, Add: 1, Remove: 1}},
			approved: true,
			matched:  []string{"dev_only"},
		},
		"replan limit aborts even matching rules": {
			group: custom,
			ctx: PlanContext{Deployment: "dev", Mode: "normal", Applyable: true, Success: true,
				Replans: MaxReplans},
			approved: false,
		},
		"failed plan is never approved": {
			group:    def,
			ctx:      PlanContext{Deployment: "prod", Mode: "normal", Applyable: true, Success: false},
			approved: false,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			result, diags := cfg.EvaluateAutoApprove(test.group, test.ctx, cty.EmptyObjectVal)
			if diags.HasErrors() {
				t.Fatal(diags.Error())
			}
			if result.Approved != test.approved {
				t.Errorf("wrong approval: got %t, want %t (reasons: %v)", result.Approved, test.approved, result.FailureReasons())
			}
			if diff := cmp.Diff(test.matched, result.MatchedRules()); test.approved && diff != "" {
				t.Errorf("wrong matched rules (-want +got):\n%s", diff)
			}
		})
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
