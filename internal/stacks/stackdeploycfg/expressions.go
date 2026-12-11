// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stackdeploycfg

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	hcljson "github.com/hashicorp/hcl/v2/json"
	ctyyaml "github.com/zclconf/go-cty-yaml"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"

	"github.com/hashicorp/terraform/internal/lang/marks"
)

// Functions is the set of functions available in deployment configuration
// expressions. It intentionally matches the set that tfc-agent
// provides, so that a configuration valid locally is valid in HCP Terraform.
var Functions = map[string]function.Function{
	"abs":             stdlib.AbsoluteFunc,
	"can":             tryfunc.CanFunc,
	"ceil":            stdlib.CeilFunc,
	"chomp":           stdlib.ChompFunc,
	"coalescelist":    stdlib.CoalesceListFunc,
	"compact":         stdlib.CompactFunc,
	"concat":          stdlib.ConcatFunc,
	"contains":        stdlib.ContainsFunc,
	"csvdecode":       stdlib.CSVDecodeFunc,
	"distinct":        stdlib.DistinctFunc,
	"element":         stdlib.ElementFunc,
	"chunklist":       stdlib.ChunklistFunc,
	"flatten":         stdlib.FlattenFunc,
	"floor":           stdlib.FloorFunc,
	"format":          stdlib.FormatFunc,
	"formatdate":      stdlib.FormatDateFunc,
	"formatlist":      stdlib.FormatListFunc,
	"indent":          stdlib.IndentFunc,
	"join":            stdlib.JoinFunc,
	"jsondecode":      stdlib.JSONDecodeFunc,
	"jsonencode":      stdlib.JSONEncodeFunc,
	"keys":            stdlib.KeysFunc,
	"log":             stdlib.LogFunc,
	"lower":           stdlib.LowerFunc,
	"max":             stdlib.MaxFunc,
	"merge":           stdlib.MergeFunc,
	"min":             stdlib.MinFunc,
	"parseint":        stdlib.ParseIntFunc,
	"pow":             stdlib.PowFunc,
	"range":           stdlib.RangeFunc,
	"regex":           stdlib.RegexFunc,
	"regexall":        stdlib.RegexAllFunc,
	"reverse":         stdlib.ReverseListFunc,
	"setintersection": stdlib.SetIntersectionFunc,
	"setproduct":      stdlib.SetProductFunc,
	"setsubtract":     stdlib.SetSubtractFunc,
	"setunion":        stdlib.SetUnionFunc,
	"signum":          stdlib.SignumFunc,
	"slice":           stdlib.SliceFunc,
	"sort":            stdlib.SortFunc,
	"split":           stdlib.SplitFunc,
	"strrev":          stdlib.ReverseFunc,
	"substr":          stdlib.SubstrFunc,
	"timeadd":         stdlib.TimeAddFunc,
	"title":           stdlib.TitleFunc,
	"trim":            stdlib.TrimFunc,
	"trimprefix":      stdlib.TrimPrefixFunc,
	"trimspace":       stdlib.TrimSpaceFunc,
	"trimsuffix":      stdlib.TrimSuffixFunc,
	"try":             tryfunc.TryFunc,
	"upper":           stdlib.UpperFunc,
	"values":          stdlib.ValuesFunc,
	"yamldecode":      ctyyaml.YAMLDecodeFunc,
	"yamlencode":      ctyyaml.YAMLEncodeFunc,
	"zipmap":          stdlib.ZipmapFunc,
}

type exprScope int

const (
	deploymentInputsScope exprScope = iota
	localsScope
)

type storeRef struct {
	Addr StoreAddr
	Key  string
	rng  hcl.Range
}

type localRef struct {
	Name string
	rng  hcl.Range
}

// referencesInExpr statically validates the references in an expression
// for the given scope, returning the references it found.
func referencesInExpr(expr hcl.Expression, scope exprScope) ([]any, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	var ret []any
	for _, traversal := range expr.Variables() {
		switch root := traversal.RootName(); root {
		case "local":
			if len(traversal) < 2 {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid reference to local",
					Detail:   "The symbol \"local\" must be followed by one more attribute access step, naming the local value to use.",
					Subject:  traversal.SourceRange().Ptr(),
				})
				continue
			}
			step, ok := traversal[1].(hcl.TraverseAttr)
			if !ok {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid reference to local",
					Detail:   "The symbol \"local\" must be followed by one attribute access, naming the local value to use.",
					Subject:  traversal[1].SourceRange().Ptr(),
				})
				continue
			}
			ret = append(ret, localRef{Name: step.Name, rng: hcl.RangeBetween(traversal[0].SourceRange(), step.SrcRange)})

		case "store":
			if scope == localsScope {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid reference in local variable",
					Detail:   "Local variables can only reference other local variables.",
					Subject:  traversal.SourceRange().Ptr(),
				})
				continue
			}
			if len(traversal) < 4 {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid reference to store",
					Detail:   "The symbol \"store\" must be followed by at least three more attribute access steps: first the store type, next the name of the store, then a key for a value within the store. It is not possible to reference an entire store (or type of stores) as a single value.",
					Subject:  traversal.SourceRange().Ptr(),
				})
				continue
			}
			typeStep, typeOK := traversal[1].(hcl.TraverseAttr)
			nameStep, nameOK := traversal[2].(hcl.TraverseAttr)
			keyStep, keyOK := traversal[3].(hcl.TraverseAttr)
			if !(typeOK && nameOK && keyOK) {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid reference to store",
					Detail:   "The store type, store name, and main requested key must all be standard attribute access steps; index ([0]) and splat (.*) traversals are not allowed.",
					Subject:  traversal.SourceRange().Ptr(),
				})
				continue
			}
			ret = append(ret, storeRef{
				Addr: StoreAddr{Type: typeStep.Name, Name: nameStep.Name},
				Key:  keyStep.Name,
				rng:  hcl.RangeBetween(traversal[0].SourceRange(), keyStep.SrcRange),
			})

		case "identity_token", "upstream_input":
			if scope == localsScope {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid reference in local variable",
					Detail:   "Local variables can only reference other local variables.",
					Subject:  traversal.SourceRange().Ptr(),
				})
				continue
			}
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  fmt.Sprintf("Unsupported reference: %s requires HCP Terraform", root),
				Detail:   fmt.Sprintf("Terraform CLI can't resolve %s references when running a stack locally.", root),
				Subject:  traversal.SourceRange().Ptr(),
			})

		default:
			if scope == localsScope {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Invalid reference in local variable",
					Detail:   "Local variables can only reference other local variables.",
					Subject:  traversal.SourceRange().Ptr(),
				})
				continue
			}
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Reference to unknown symbol",
				Detail:   fmt.Sprintf("There is no referenceable symbol named %q in this context.", root),
				Subject:  traversal[0].SourceRange().Ptr(),
			})
		}
	}
	return ret, diags
}

// EvaluateLocals evaluates all of the local values. Locals may refer only to
// other locals.
func (c *Config) EvaluateLocals() (cty.Value, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	names := make([]string, 0, len(c.Locals))
	for name := range c.Locals {
		names = append(names, name)
	}
	sort.Strings(names)

	values := make(map[string]cty.Value, len(names))
	for _, name := range names {
		_, moreDiags := c.evaluateLocal(name, nil, values)
		diags = append(diags, moreDiags...)
	}
	for name, v := range values {
		if v == cty.NilVal {
			values[name] = cty.DynamicVal
		}
	}
	return cty.ObjectVal(values), diags
}

func (c *Config) evaluateLocal(name string, path []string, values map[string]cty.Value) (cty.Value, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	for _, visited := range path {
		if visited == name {
			path = append(path, name)
			return cty.NilVal, diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Cycle detected in local variable references",
				Detail:   "A cycle was detected in the references between local variables: " + strings.Join(path, " -> "),
				Subject:  c.Locals[path[0]].DeclRange.Ptr(),
			})
		}
	}
	if v, ok := values[name]; ok {
		return v, diags
	}
	path = append(path, name)

	local := c.Locals[name]
	refs, diags := referencesInExpr(local.Expr, localsScope)
	required := make(map[string]cty.Value)
	for _, ref := range refs {
		ref := ref.(localRef)
		if _, ok := c.Locals[ref.Name]; !ok {
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Invalid reference in local variable",
				Detail:   fmt.Sprintf("Local variable %q does not exist.", ref.Name),
				Subject:  ref.rng.Ptr(),
			})
			continue
		}
		v, moreDiags := c.evaluateLocal(ref.Name, path, values)
		diags = append(diags, moreDiags...)
		required[ref.Name] = v
	}

	values[name] = cty.NilVal
	if diags.HasErrors() {
		return cty.NilVal, diags
	}
	for _, v := range required {
		if v == cty.NilVal {
			return cty.NilVal, diags
		}
	}

	v, moreDiags := local.Expr.Value(&hcl.EvalContext{
		Variables: map[string]cty.Value{"local": cty.ObjectVal(required)},
		Functions: Functions,
	})
	diags = append(diags, moreDiags...)
	if moreDiags.HasErrors() {
		return cty.NilVal, diags
	}
	values[name] = v
	return v, diags
}

// LoadStores reads all of the tfvars stores, returning their values keyed by
// store address and then by variable name.
func (c *Config) LoadStores(locals cty.Value) (map[StoreAddr]map[string]cty.Value, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	ret := make(map[StoreAddr]map[string]cty.Value, len(c.Stores))
	for addr, store := range c.Stores {
		evalCtx := &hcl.EvalContext{Variables: map[string]cty.Value{"local": locals}}
		pathVal, moreDiags := store.Path.Value(evalCtx)
		diags = append(diags, moreDiags...)
		if moreDiags.HasErrors() {
			continue
		}
		pathVal, err := convert.Convert(pathVal, cty.String)
		if err != nil || pathVal.IsNull() || !pathVal.IsKnown() {
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Invalid tfvars path value",
				Detail:   "The \"path\" attribute for tfvars stores must be a string.",
				Subject:  store.Path.Range().Ptr(),
			})
			continue
		}
		relPath := pathVal.AsString()
		cleaned := filepath.ToSlash(filepath.Clean(relPath))
		if !fs.ValidPath(cleaned) {
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Invalid path for tfvars store",
				Detail:   fmt.Sprintf("Received a path argument of %q, which is not valid. The path must be relative path to a variables file inside the deployment configuration directory.", relPath),
				Subject:  store.DeclRange.Ptr(),
			})
			continue
		}
		filename := filepath.Join(c.Dir, filepath.FromSlash(cleaned))
		src, err := os.ReadFile(filename)
		if err != nil {
			detail := fmt.Sprintf("Error reading variables file %q: %s.", relPath, err)
			if os.IsNotExist(err) {
				detail = fmt.Sprintf("The variables file %q does not exist.", relPath)
			}
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Failed to read variables file",
				Detail:   detail,
				Subject:  store.DeclRange.Ptr(),
			})
			continue
		}
		values, moreDiags := parseTfvars(src, filename)
		diags = append(diags, moreDiags...)
		ret[addr] = values
	}
	return ret, diags
}

func parseTfvars(src []byte, filename string) (map[string]cty.Value, hcl.Diagnostics) {
	var f *hcl.File
	var diags hcl.Diagnostics
	if strings.HasSuffix(filename, ".json") {
		f, diags = hcljson.Parse(src, filename)
	} else {
		f, diags = hclsyntax.ParseConfig(src, filename, hcl.InitialPos)
	}
	if f == nil || f.Body == nil {
		return nil, diags
	}
	attrs, moreDiags := f.Body.JustAttributes()
	diags = append(diags, moreDiags...)
	values := make(map[string]cty.Value, len(attrs))
	for name, attr := range attrs {
		v, moreDiags := attr.Expr.Value(nil)
		diags = append(diags, moreDiags...)
		values[name] = v
	}
	return values, diags
}

// InputVariable describes what the stack configuration declares about one
// of its root input variables, as reported by
// Stacks.FindStackConfigurationComponents.
type InputVariable struct {
	Optional  bool
	Sensitive bool
	Ephemeral bool
}

// InputValue is the result of evaluating one entry in a deployment's inputs.
type InputValue struct {
	Value cty.Value
	Range hcl.Range
}

// DeploymentInputs evaluates the given deployment's inputs argument, applying
// the same rules about sensitive and ephemeral values that tfc-agent
// applies before sending the values to Terraform Core.
func (c *Config) DeploymentInputs(name string, locals cty.Value, stores map[StoreAddr]map[string]cty.Value, vars map[string]InputVariable) (map[string]InputValue, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	d := c.Deployments[name]
	if d == nil || d.Inputs == nil {
		return nil, diags
	}

	pairs, moreDiags := hcl.ExprMap(d.Inputs)
	diags = append(diags, moreDiags...)
	if moreDiags.HasErrors() {
		return nil, diags
	}

	ret := make(map[string]InputValue, len(pairs))
	for _, pair := range pairs {
		varName := hcl.ExprAsKeyword(pair.Key)
		if varName == "" {
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Invalid input variable definition",
				Detail:   "Must be a single identifier naming the input variable that will be defined.",
				Subject:  pair.Key.Range().Ptr(),
			})
			continue
		}
		if _, exists := ret[varName]; exists {
			diags = diags.Append(&hcl.Diagnostic{
				Severity: hcl.DiagError,
				Summary:  "Duplicate input variable definition",
				Detail:   fmt.Sprintf("The input variable %q was already defined by an earlier entry in this object.", varName),
				Subject:  pair.Key.Range().Ptr(),
			})
			continue
		}

		evalCtx, moreDiags := c.inputsEvalContext(pair.Value, locals, stores)
		diags = append(diags, moreDiags...)
		if moreDiags.HasErrors() {
			continue
		}
		v, moreDiags := pair.Value.Value(evalCtx)
		diags = append(diags, moreDiags...)
		if moreDiags.HasErrors() {
			continue
		}

		decl := vars[varName]
		v, ephemeral, sensitive := splitMarks(v)
		if ephemeral && !decl.Ephemeral {
			diags = diags.Append(&hcl.Diagnostic{
				Severity:    hcl.DiagError,
				Summary:     "Ephemeral value not allowed",
				Detail:      fmt.Sprintf("Cannot use an ephemeral value for input variable %q, because it is not declared as accepting ephemeral values.", varName),
				Subject:     pair.Key.Range().Ptr(),
				Expression:  pair.Value,
				EvalContext: evalCtx,
			})
			v = cty.UnknownVal(v.Type())
		}
		if sensitive && !decl.Sensitive {
			diags = diags.Append(&hcl.Diagnostic{
				Severity:    hcl.DiagError,
				Summary:     "Sensitive value not allowed",
				Detail:      fmt.Sprintf("Cannot use a sensitive value for input variable %q, because it is not declared as sensitive.", varName),
				Subject:     pair.Key.Range().Ptr(),
				Expression:  pair.Value,
				EvalContext: evalCtx,
			})
			v = cty.UnknownVal(v.Type())
		}

		ret[varName] = InputValue{Value: v, Range: pair.Value.Range()}
	}
	return ret, diags
}

func (c *Config) inputsEvalContext(expr hcl.Expression, locals cty.Value, stores map[StoreAddr]map[string]cty.Value) (*hcl.EvalContext, hcl.Diagnostics) {
	refs, diags := referencesInExpr(expr, deploymentInputsScope)
	if diags.HasErrors() {
		return nil, diags
	}

	localVals := make(map[string]cty.Value)
	storeVals := make(map[string]map[string]map[string]cty.Value)
	for _, ref := range refs {
		switch ref := ref.(type) {
		case localRef:
			if _, ok := c.Locals[ref.Name]; !ok {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Reference to undeclared local variable",
					Detail:   fmt.Sprintf("The deployments configuration has no declaration for local variable %q.", ref.Name),
					Subject:  ref.rng.Ptr(),
				})
				continue
			}
			localVals[ref.Name] = locals.GetAttr(ref.Name)
		case storeRef:
			store, ok := stores[ref.Addr]
			if !ok {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Reference to unknown store",
					Detail:   fmt.Sprintf("The store %s is either not available in the deployments configuration, or could not be loaded.", ref.Addr),
					Subject:  ref.rng.Ptr(),
				})
				continue
			}
			v, ok := store[ref.Key]
			if !ok {
				diags = diags.Append(&hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Reference to missing store value",
					Detail:   fmt.Sprintf("The store %s does not contain a value for the key %s.", ref.Addr, ref.Key),
					Subject:  ref.rng.Ptr(),
				})
				continue
			}
			byType, ok := storeVals[ref.Addr.Type]
			if !ok {
				byType = make(map[string]map[string]cty.Value)
				storeVals[ref.Addr.Type] = byType
			}
			byName, ok := byType[ref.Addr.Name]
			if !ok {
				byName = make(map[string]cty.Value)
				byType[ref.Addr.Name] = byName
			}
			byName[ref.Key] = v
		}
	}

	storeTypes := make(map[string]cty.Value, len(storeVals))
	for typeName, byType := range storeVals {
		names := make(map[string]cty.Value, len(byType))
		for name, vals := range byType {
			names[name] = cty.ObjectVal(vals)
		}
		storeTypes[typeName] = cty.ObjectVal(names)
	}

	return &hcl.EvalContext{
		Variables: map[string]cty.Value{
			"local": cty.ObjectVal(localVals),
			"store": cty.ObjectVal(storeTypes),
		},
		Functions: Functions,
	}, diags
}

func splitMarks(v cty.Value) (unmarked cty.Value, ephemeral bool, sensitive bool) {
	unmarked, ms := v.UnmarkDeep()
	if _, ok := ms[marks.Ephemeral]; ok {
		ephemeral = true
		delete(ms, marks.Ephemeral)
	}
	if _, ok := ms[marks.Sensitive]; ok {
		sensitive = true
		delete(ms, marks.Sensitive)
	}
	return unmarked.WithMarks(ms), ephemeral, sensitive
}
