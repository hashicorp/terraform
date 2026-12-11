// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stackdeploycfg

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

const (
	nativeSuffix = ".tfdeploy.hcl"
	jsonSuffix   = ".tfdeploy.json"
)

// Config is the merged content of all of the deployment configuration files in a single directory.
type Config struct {
	// Dir is the directory the configuration was loaded from. Relative paths
	// in tfvars stores are resolved against it.
	Dir string

	// Deployments are all of the declared deployments, keyed by name.
	// DeploymentOrder records their declaration order across files (files
	// are visited in lexical order), which Stacks CE uses as the order in
	// which to plan and apply them.
	Deployments     map[string]*Deployment
	DeploymentOrder []string

	// Groups are the explicitly-declared deployment groups.
	Groups map[string]*DeploymentGroup

	// AutoApproveRules are the deployment_auto_approve blocks, keyed by name.
	AutoApproveRules       map[string]*AutoApproveRule
	LegacyAutoApproveRules []*AutoApproveRule

	Stores map[StoreAddr]*TfvarsStore
	Locals map[string]*Local
}

// Deployment is a deployment block.
type Deployment struct {
	Name string

	// Inputs is the "inputs" expression, or nil if it was omitted.
	Inputs hcl.Expression

	Destroy bool

	// Group is the name of the explicitly-assigned deployment group, or the
	// empty string if the deployment belongs to its own implicit default
	// group.
	Group      string
	GroupRange hcl.Range

	DeclRange hcl.Range
}

// DeploymentGroup is a deployment_group block.
type DeploymentGroup struct {
	Name string

	// AutoApproveChecks are the names of the deployment_auto_approve rules
	// referenced by the auto_approve_checks argument.
	AutoApproveChecks []string

	// EagerPlan is "on" (the default) or "off".
	EagerPlan string

	// FailureTolerance is nil when the group has no tolerance limit.
	FailureTolerance *int

	DeclRange hcl.Range
}

// AutoApproveRule is a deployment_auto_approve block, or a legacy
// orchestrate "auto_approve" block.
type AutoApproveRule struct {
	Name        string
	Description hcl.Expression
	Checks      []*CheckRule

	// Preconditions marks a built-in rule whose checks must all pass for any
	// other rule in the set to be able to approve a plan.
	Preconditions bool

	DeclRange hcl.Range
}

// CheckRule is a check block inside an auto-approve rule.
type CheckRule struct {
	Condition hcl.Expression
	Reason    hcl.Expression
	DeclRange hcl.Range
}

// StoreAddr is the address of a store block.
type StoreAddr struct {
	Type string
	Name string
}

func (a StoreAddr) String() string {
	return a.Type + "." + a.Name
}

// TfvarsStore is a store "tfvars" block.
type TfvarsStore struct {
	Addr      StoreAddr
	Path      hcl.Expression
	DeclRange hcl.Range
}

// Local is a single local value declared in a locals block.
type Local struct {
	Name      string
	Expr      hcl.Expression
	DeclRange hcl.Range
}

// DefaultGroupName returns the name of the implicit deployment group that
// contains only the given deployment. This matches the naming used by HCP
// Terraform.
func DefaultGroupName(deployment string) string {
	return fmt.Sprintf("%s_default", deployment)
}

// IsDeploymentConfigFile returns true if the given filename has one of the
// deployment configuration file suffixes.
func IsDeploymentConfigFile(name string) bool {
	return strings.HasSuffix(name, nativeSuffix) || strings.HasSuffix(name, jsonSuffix)
}

// LoadDir loads and merges all of the deployment configuration files in the
// given directory.
//
// It returns an error diagnostic if the directory contains no deployment
// configuration files, because a stack configuration cannot be planned
// without at least one deployment.
func LoadDir(dir string) (*Config, hcl.Diagnostics) {
	var diags hcl.Diagnostics

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Failed to read deployment configuration directory",
			Detail:   fmt.Sprintf("Could not read %s: %s.", dir, err),
		})
	}

	var filenames []string
	for _, entry := range entries {
		if entry.IsDir() || !IsDeploymentConfigFile(entry.Name()) {
			continue
		}
		filenames = append(filenames, entry.Name())
	}
	sort.Strings(filenames)

	if len(filenames) == 0 {
		return nil, diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Missing .tfdeploy.hcl or .tfdeploy.json files",
			Detail:   "No .tfdeploy.hcl or .tfdeploy.json files were found in the configuration directory. At least one must exist.",
		})
	}

	cfg := newConfig(dir)
	parser := hclparse.NewParser()
	for _, name := range filenames {
		path := filepath.Join(dir, name)
		var f *hcl.File
		var moreDiags hcl.Diagnostics
		if strings.HasSuffix(name, jsonSuffix) {
			f, moreDiags = parser.ParseJSONFile(path)
		} else {
			f, moreDiags = parser.ParseHCLFile(path)
		}
		diags = append(diags, moreDiags...)
		if f == nil {
			continue
		}
		diags = append(diags, cfg.decodeFile(f.Body)...)
	}

	diags = append(diags, cfg.validateReferences()...)
	return cfg, diags
}

// LoadSource decodes a single deployment configuration file from the given
// source bytes. It's primarily useful for tests.
func LoadSource(dir, filename string, src []byte) (*Config, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	parser := hclparse.NewParser()
	var f *hcl.File
	if strings.HasSuffix(filename, jsonSuffix) {
		f, diags = parser.ParseJSON(src, filename)
	} else {
		f, diags = parser.ParseHCL(src, filename)
	}
	cfg := newConfig(dir)
	if f == nil {
		return cfg, diags
	}
	diags = append(diags, cfg.decodeFile(f.Body)...)
	diags = append(diags, cfg.validateReferences()...)
	return cfg, diags
}

func newConfig(dir string) *Config {
	return &Config{
		Dir:              dir,
		Deployments:      make(map[string]*Deployment),
		Groups:           make(map[string]*DeploymentGroup),
		AutoApproveRules: make(map[string]*AutoApproveRule),
		Stores:           make(map[StoreAddr]*TfvarsStore),
		Locals:           make(map[string]*Local),
	}
}

var rootSchema = &hcl.BodySchema{
	Blocks: []hcl.BlockHeaderSchema{
		{Type: "deployment", LabelNames: []string{"name"}},
		{Type: "deployment_group", LabelNames: []string{"name"}},
		{Type: "deployment_auto_approve", LabelNames: []string{"name"}},
		{Type: "identity_token", LabelNames: []string{"name"}},
		{Type: "orchestrate", LabelNames: []string{"type", "name"}},
		{Type: "store", LabelNames: []string{"type", "name"}},
		{Type: "locals"},
		{Type: "upstream_input", LabelNames: []string{"name"}},
		{Type: "publish_output", LabelNames: []string{"name"}},
	},
}

func (c *Config) decodeFile(body hcl.Body) hcl.Diagnostics {
	var diags hcl.Diagnostics
	content, moreDiags := body.Content(rootSchema)
	diags = append(diags, moreDiags...)
	if content == nil {
		return diags
	}

	for _, block := range content.Blocks {
		switch block.Type {
		case "deployment":
			diags = append(diags, c.decodeDeployment(block)...)
		case "deployment_group":
			diags = append(diags, c.decodeDeploymentGroup(block)...)
		case "deployment_auto_approve":
			rule, moreDiags := decodeAutoApproveRule(block.Labels[0], block.LabelRanges[0], block)
			diags = append(diags, moreDiags...)
			if rule == nil {
				continue
			}
			if existing, exists := c.AutoApproveRules[rule.Name]; exists {
				diags = append(diags, duplicateDiag("deployment_auto_approve", rule.Name, existing.DeclRange, block.DefRange))
				continue
			}
			c.AutoApproveRules[rule.Name] = rule
		case "orchestrate":
			diags = append(diags, c.decodeOrchestrate(block)...)
		case "store":
			diags = append(diags, c.decodeStore(block)...)
		case "locals":
			diags = append(diags, c.decodeLocals(block)...)
		case "identity_token":
			diags = append(diags, hcpOnlyDiag(
				"identity_token blocks",
				"Identity tokens are issued by HCP Terraform for workload identity (OIDC) authentication. When running locally, configure provider credentials through the provider's usual environment variables or a tfvars store instead.",
				block.DefRange,
			))
		case "upstream_input":
			diags = append(diags, hcpOnlyDiag(
				"upstream_input blocks",
				"Linked stacks are coordinated by HCP Terraform. When running locally, pass the values through a tfvars store or deployment inputs instead.",
				block.DefRange,
			))
		case "publish_output":
			diags = append(diags, hcpOnlyDiag(
				"publish_output blocks",
				"Published outputs are stored by HCP Terraform for use by linked stacks. When running locally, use output blocks in the stack configuration instead.",
				block.DefRange,
			))
		}
	}
	return diags
}

var deploymentSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "inputs"},
		{Name: "destroy"},
		{Name: "migrate"},
		{Name: "deployment_group"},
	},
}

func (c *Config) decodeDeployment(block *hcl.Block) hcl.Diagnostics {
	var diags hcl.Diagnostics
	ret := &Deployment{
		Name:      block.Labels[0],
		DeclRange: block.DefRange,
	}
	if !hclsyntax.ValidIdentifier(ret.Name) {
		return diags.Append(invalidNameDiag("Invalid deployment name", block.LabelRanges[0]))
	}

	content, moreDiags := block.Body.Content(deploymentSchema)
	diags = append(diags, moreDiags...)
	if moreDiags.HasErrors() {
		return diags
	}

	if attr, ok := content.Attributes["inputs"]; ok {
		ret.Inputs = attr.Expr
		_, moreDiags := referencesInExpr(attr.Expr, deploymentInputsScope)
		diags = append(diags, moreDiags...)
	}

	if attr, ok := content.Attributes["destroy"]; ok {
		v, moreDiags := constantBool(attr, "Invalid value for destroy attribute", "Destroy attribute must be set to a valid boolean value.")
		diags = append(diags, moreDiags...)
		ret.Destroy = v
	}

	if attr, ok := content.Attributes["migrate"]; ok {
		diags = diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagWarning,
			Summary:  "The migrate attribute is ignored",
			Detail:   "The migrate attribute controls how HCP Terraform imports a migrated state for this deployment. It has no effect when running locally.",
			Subject:  attr.Range.Ptr(),
		})
	}

	if attr, ok := content.Attributes["deployment_group"]; ok {
		name, moreDiags := singleNameRef(attr.Expr, "deployment_group", "Invalid deployment group reference", "The deployment_group argument must be a reference to a deployment group, like deployment_group.example.")
		diags = append(diags, moreDiags...)
		ret.Group = name
		ret.GroupRange = attr.Range
	}

	if existing, exists := c.Deployments[ret.Name]; exists {
		return append(diags, duplicateDiag("deployment", ret.Name, existing.DeclRange, ret.DeclRange))
	}
	c.Deployments[ret.Name] = ret
	c.DeploymentOrder = append(c.DeploymentOrder, ret.Name)
	return diags
}

var deploymentGroupSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "auto_approve_checks"},
		{Name: "eager_plan"},
		{Name: "failure_tolerance"},
	},
}

func (c *Config) decodeDeploymentGroup(block *hcl.Block) hcl.Diagnostics {
	var diags hcl.Diagnostics
	ret := &DeploymentGroup{
		Name:      block.Labels[0],
		EagerPlan: "on",
		DeclRange: block.DefRange,
	}
	if !hclsyntax.ValidIdentifier(ret.Name) {
		return diags.Append(invalidNameDiag("Invalid deployment group name", block.LabelRanges[0]))
	}

	content, moreDiags := block.Body.Content(deploymentGroupSchema)
	diags = append(diags, moreDiags...)
	if moreDiags.HasErrors() {
		return diags
	}

	if attr, ok := content.Attributes["auto_approve_checks"]; ok {
		exprs, moreDiags := hcl.ExprList(attr.Expr)
		diags = append(diags, moreDiags...)
		for _, expr := range exprs {
			name, moreDiags := singleNameRef(expr, "deployment_auto_approve", "Invalid deployment auto-approve rule reference", "Each element of auto_approve_checks must be a reference to a deployment_auto_approve block, like deployment_auto_approve.example.")
			diags = append(diags, moreDiags...)
			if name != "" {
				ret.AutoApproveChecks = append(ret.AutoApproveChecks, name)
			}
		}
	}

	if attr, ok := content.Attributes["eager_plan"]; ok {
		v, moreDiags := attr.Expr.Value(nil)
		diags = append(diags, moreDiags...)
		if !moreDiags.HasErrors() && !v.IsNull() {
			v, err := convert.Convert(v, cty.String)
			if err != nil || !v.IsKnown() || (v.AsString() != "on" && v.AsString() != "off") {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid value for eager_plan attribute",
					Detail:   "eager_plan must be set to either \"on\" or \"off\".",
					Subject:  attr.Range.Ptr(),
				})
			} else {
				ret.EagerPlan = v.AsString()
			}
		}
	}

	if attr, ok := content.Attributes["failure_tolerance"]; ok {
		v, moreDiags := attr.Expr.Value(nil)
		diags = append(diags, moreDiags...)
		if !moreDiags.HasErrors() && !v.IsNull() {
			invalid := &hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Invalid value for failure_tolerance attribute",
				Detail:   "failure_tolerance must be a non-negative integer.",
				Subject:  attr.Range.Ptr(),
			}
			v, err := convert.Convert(v, cty.Number)
			if err != nil || !v.IsKnown() || !v.AsBigFloat().IsInt() {
				diags = diags.Append(invalid)
			} else if n, _ := v.AsBigFloat().Int64(); n < 0 {
				diags = diags.Append(invalid)
			} else {
				tolerance := int(n)
				ret.FailureTolerance = &tolerance
			}
		}
	}

	if existing, exists := c.Groups[ret.Name]; exists {
		return append(diags, duplicateDiag("deployment_group", ret.Name, existing.DeclRange, ret.DeclRange))
	}
	c.Groups[ret.Name] = ret
	return diags
}

func (c *Config) decodeOrchestrate(block *hcl.Block) hcl.Diagnostics {
	var diags hcl.Diagnostics
	switch block.Labels[0] {
	case "auto_approve":
		diags = diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagWarning,
			Summary:  "Orchestrate auto-approve rules are deprecated",
			Detail: "Please use the deployment_auto_approve block instead.\n" +
				"The orchestrate block is still supported for backwards compatibility, \n" +
				"but will be removed in a future version.",
			Subject: block.LabelRanges[0].Ptr(),
		})
		rule, moreDiags := decodeAutoApproveRule(block.Labels[1], block.LabelRanges[1], block)
		diags = append(diags, moreDiags...)
		if rule != nil {
			c.LegacyAutoApproveRules = append(c.LegacyAutoApproveRules, rule)
		}
	case "replan":
		diags = diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagWarning,
			Summary:  "Orchestrate replan rules are deprecated",
			Detail: "The specified replan rule will be ignored and have no affect.\n" +
				"In the future, specifying a replan rule will be an error.\n" +
				"Please remove this block from your configuration to ensure future compatibility.",
			Subject: block.LabelRanges[0].Ptr(),
		})
	default:
		diags = diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Invalid rule type",
			Detail:   fmt.Sprintf("Orchestration rule type %q is not recognized.", block.Labels[0]),
			Subject:  block.LabelRanges[0].Ptr(),
		})
	}
	return diags
}

var autoApproveRuleSchema = &hcl.BodySchema{
	Blocks:     []hcl.BlockHeaderSchema{{Type: "check"}},
	Attributes: []hcl.AttributeSchema{{Name: "description"}},
}

var checkRuleSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "condition", Required: true},
		{Name: "reason", Required: true},
	},
}

func decodeAutoApproveRule(name string, nameRange hcl.Range, block *hcl.Block) (*AutoApproveRule, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	if !hclsyntax.ValidIdentifier(name) {
		return nil, diags.Append(invalidNameDiag("Invalid deployment auto-approve rule name", nameRange))
	}
	ret := &AutoApproveRule{
		Name:      name,
		DeclRange: block.DefRange,
	}

	content, moreDiags := block.Body.Content(autoApproveRuleSchema)
	diags = append(diags, moreDiags...)
	if content == nil {
		return nil, diags
	}
	if attr, ok := content.Attributes["description"]; ok {
		ret.Description = attr.Expr
	}
	for _, checkBlock := range content.Blocks {
		checkContent, moreDiags := checkBlock.Body.Content(checkRuleSchema)
		diags = append(diags, moreDiags...)
		if moreDiags.HasErrors() {
			continue
		}
		check := &CheckRule{
			Condition: checkContent.Attributes["condition"].Expr,
			Reason:    checkContent.Attributes["reason"].Expr,
			DeclRange: checkBlock.DefRange,
		}
		if len(check.Condition.Variables()) == 0 {
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Invalid check expression",
				Detail:   "The condition expression must refer to at least one context value, or its result would not be checking anything.",
				Subject:  check.Condition.Range().Ptr(),
			})
		}
		ret.Checks = append(ret.Checks, check)
	}
	if len(ret.Checks) == 0 {
		diags = diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "At least one check is required",
			Detail:   "This rule has no checks, which makes it unconditionally pass. All rules are required to have at least one check.",
			Subject:  block.DefRange.Ptr(),
		})
	}
	return ret, diags
}

var tfvarsStoreSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{{Name: "path", Required: true}},
}

func (c *Config) decodeStore(block *hcl.Block) hcl.Diagnostics {
	var diags hcl.Diagnostics
	addr := StoreAddr{Type: block.Labels[0], Name: block.Labels[1]}
	if !hclsyntax.ValidIdentifier(addr.Name) {
		return diags.Append(invalidNameDiag("Invalid store name", block.LabelRanges[1]))
	}

	switch addr.Type {
	case "tfvars":
		content, moreDiags := block.Body.Content(tfvarsStoreSchema)
		diags = append(diags, moreDiags...)
		if moreDiags.HasErrors() {
			return diags
		}
		if existing, exists := c.Stores[addr]; exists {
			return append(diags, duplicateDiag("store", addr.String(), existing.DeclRange, block.DefRange))
		}
		c.Stores[addr] = &TfvarsStore{
			Addr:      addr,
			Path:      content.Attributes["path"].Expr,
			DeclRange: block.DefRange,
		}
	case "varset":
		diags = diags.Append(hcpOnlyDiag(
			"varset stores",
			"Variable sets are stored in HCP Terraform. When running locally, use a store \"tfvars\" block that refers to a local variables file instead.",
			block.DefRange,
		))
	default:
		diags = diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  "Invalid store type",
			Detail:   fmt.Sprintf("Store type %q is not supported. Valid values are \"varset\", \"tfvars\".", addr.Type),
			Subject:  block.LabelRanges[0].Ptr(),
		})
	}
	return diags
}

func (c *Config) decodeLocals(block *hcl.Block) hcl.Diagnostics {
	attrs, diags := block.Body.JustAttributes()
	for name, attr := range attrs {
		if !hclsyntax.ValidIdentifier(name) {
			diags = diags.Append(invalidNameDiag("Invalid local value name", attr.NameRange))
			continue
		}
		if existing, exists := c.Locals[name]; exists {
			diags = append(diags, duplicateDiag("local value", name, existing.DeclRange, attr.Range))
			continue
		}
		c.Locals[name] = &Local{
			Name:      name,
			Expr:      attr.Expr,
			DeclRange: attr.Range,
		}
	}
	return diags
}

// validateReferences checks the cross-references between blocks that can
// be checked statically, once all files have been merged.
func (c *Config) validateReferences() hcl.Diagnostics {
	var diags hcl.Diagnostics
	for _, name := range c.DeploymentOrder {
		d := c.Deployments[name]
		if d.Group == "" {
			continue
		}
		if _, ok := c.Groups[d.Group]; !ok {
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Invalid deployment group reference",
				Detail:   fmt.Sprintf("There is no deployment_group block named %q.", d.Group),
				Subject:  d.GroupRange.Ptr(),
			})
		}
	}
	for _, g := range c.Groups {
		for _, check := range g.AutoApproveChecks {
			if _, ok := c.AutoApproveRules[check]; !ok {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid deployment auto-approve rule reference",
					Detail:   fmt.Sprintf("There is no deployment_auto_approve block named %q.", check),
					Subject:  g.DeclRange.Ptr(),
				})
			}
		}
	}
	return diags
}

// Group describes a deployment group after resolving implicit default
// groups. Every deployment belongs to exactly one Group.
type Group struct {
	Name string

	// Implicit is true for a default group created for a deployment with no
	// deployment_group argument.
	Implicit bool

	// Deployments are the names of the member deployments, in declaration
	// order.
	Deployments []string

	// AutoApproveRules are the user-defined rules that apply to plans in this
	// group, including any legacy orchestrate rules.
	AutoApproveRules []*AutoApproveRule

	EagerPlan        bool
	FailureTolerance *int
}

// ResolvedGroups returns every deployment group that has at least one
// member deployment, ordered by the declaration order of each group's first
// deployment.
func (c *Config) ResolvedGroups() []*Group {
	byName := make(map[string]*Group)
	var ret []*Group
	for _, name := range c.DeploymentOrder {
		d := c.Deployments[name]
		groupName := d.Group
		implicit := groupName == ""
		if implicit {
			groupName = DefaultGroupName(d.Name)
		}
		g, ok := byName[groupName]
		if !ok {
			g = &Group{
				Name:      groupName,
				Implicit:  implicit,
				EagerPlan: true,
			}
			if decl, ok := c.Groups[groupName]; ok && !implicit {
				g.EagerPlan = decl.EagerPlan != "off"
				g.FailureTolerance = decl.FailureTolerance
				for _, check := range decl.AutoApproveChecks {
					if rule, ok := c.AutoApproveRules[check]; ok {
						g.AutoApproveRules = append(g.AutoApproveRules, rule)
					}
				}
			}
			g.AutoApproveRules = append(g.AutoApproveRules, c.LegacyAutoApproveRules...)
			byName[groupName] = g
			ret = append(ret, g)
		}
		g.Deployments = append(g.Deployments, name)
	}
	return ret
}

func constantBool(attr *hcl.Attribute, summary, detail string) (bool, hcl.Diagnostics) {
	v, diags := attr.Expr.Value(nil)
	if diags.HasErrors() {
		return false, diags
	}
	v, err := convert.Convert(v, cty.Bool)
	if err != nil || v.IsNull() || !v.IsKnown() {
		return false, diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  summary,
			Detail:   detail,
			Subject:  attr.Range.Ptr(),
		})
	}
	return v.True(), diags
}

func singleNameRef(expr hcl.Expression, rootName, summary, detail string) (string, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	traversal, moreDiags := hcl.AbsTraversalForExpr(expr)
	if moreDiags.HasErrors() || len(traversal) != 2 || traversal.RootName() != rootName {
		return "", diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  summary,
			Detail:   detail,
			Subject:  expr.Range().Ptr(),
		})
	}
	step, ok := traversal[1].(hcl.TraverseAttr)
	if !ok {
		return "", diags.Append(&hcl.Diagnostic{
			Severity: hcl.DiagError,
			Summary:  summary,
			Detail:   detail,
			Subject:  expr.Range().Ptr(),
		})
	}
	return step.Name, diags
}

func hcpOnlyDiag(what, detail string, rng hcl.Range) *hcl.Diagnostic {
	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  fmt.Sprintf("Unsupported block type: %s require HCP Terraform", what),
		Detail:   fmt.Sprintf("Terraform CLI can't use %s when running a stack locally. %s", what, detail),
		Subject:  rng.Ptr(),
	}
}

func invalidNameDiag(summary string, rng hcl.Range) *hcl.Diagnostic {
	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  summary,
		Detail:   "Names must start with a letter or underscore and may contain only letters, digits, underscores, and dashes.",
		Subject:  rng.Ptr(),
	}
}

func duplicateDiag(kind, name string, prev, this hcl.Range) *hcl.Diagnostic {
	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  fmt.Sprintf("Duplicate %s declaration", kind),
		Detail:   fmt.Sprintf("A %s named %q was already declared at %s. Names must be unique.", kind, name, prev),
		Subject:  this.Ptr(),
	}
}
