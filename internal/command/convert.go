// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package command

import (
	"bytes"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/hashicorp/terraform/internal/command/arguments"
	"github.com/hashicorp/terraform/internal/command/views"
	"github.com/hashicorp/terraform/internal/replacefile"
	"github.com/hashicorp/terraform/internal/terraform"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// ConvertCommand is a Command implementation that converts a JSON file of
// values into HCL and writes a sibling .tfvars file.
type ConvertCommand struct {
	Meta
}

func (c *ConvertCommand) Run(args []string) int {
	var diags tfdiags.Diagnostics

	common, args := arguments.ParseView(args)
	c.View.Configure(common)

	parsed, parseDiags := arguments.ParseConvert(args)
	diags = diags.Append(parseDiags)
	view := views.NewConvert(c.View)
	if diags.HasErrors() {
		view.Diagnostics(diags)
		return 1
	}

	c.input = parsed.InputEnabled

	src, err := os.ReadFile(parsed.JSONPath)
	if err != nil {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Failed to read JSON file",
			fmt.Sprintf("Could not read %s: %s.", parsed.JSONPath, err),
		))
		view.Diagnostics(diags)
		return 1
	}

	hclSrc, convDiags := jsonToHCL(src)
	diags = diags.Append(convDiags)
	if diags.HasErrors() {
		view.Diagnostics(diags)
		return 1
	}

	outPath, pathDiags := tfvarsOutputPath(parsed.JSONPath)
	diags = diags.Append(pathDiags)
	if diags.HasErrors() {
		view.Diagnostics(diags)
		return 1
	}

	replaced, ok, writeDiags := c.prepareOutput(outPath)
	diags = diags.Append(writeDiags)
	if diags.HasErrors() || !ok {
		view.Diagnostics(diags)
		return 1
	}

	if err := replacefile.AtomicWriteFile(outPath, hclSrc, 0644); err != nil {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Failed to write HCL file",
			fmt.Sprintf("Could not write %s: %s.", outPath, err),
		))
		view.Diagnostics(diags)
		return 1
	}

	view.Wrote(outPath, replaced)
	return 0
}

// prepareOutput reports whether outPath already exists. When it does, the
// user must confirm before it is replaced. ok is false when the write should
// not proceed. Existing contents are never changed on the not-ok path.
func (c *ConvertCommand) prepareOutput(outPath string) (replaced bool, ok bool, diags tfdiags.Diagnostics) {
	_, err := os.Stat(outPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, true, diags
		}
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Failed to check output file",
			fmt.Sprintf("Could not inspect %s: %s.", outPath, err),
		))
		return false, false, diags
	}

	if !c.Input() {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Not overwriting existing file",
			fmt.Sprintf("The file %q already exists. Terraform will not replace it without confirmation. Re-run without -input=false to be prompted.", outPath),
		))
		return true, false, diags
	}

	confirmed, err := c.confirm(&terraform.InputOpts{
		Id:          "convert-overwrite-tfvars",
		Query:       fmt.Sprintf("Do you want to overwrite %q?", outPath),
		Description: "This file already exists. Answering \"yes\" replaces its contents with the converted HCL. Answering \"no\" leaves it unchanged.",
		Default:     "no",
	})
	if err != nil {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Failed to confirm overwrite",
			fmt.Sprintf("Could not ask whether to overwrite %s: %s. The existing file was left unchanged.", outPath, err),
		))
		return true, false, diags
	}
	if !confirmed {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Not overwriting existing file",
			fmt.Sprintf("The file %q already exists, and the overwrite was not confirmed. The existing file was left unchanged.", outPath),
		))
		return true, false, diags
	}

	return true, true, diags
}

// tfvarsOutputPath maps a JSON input path to the sibling .tfvars path.
// "filename.json" becomes "filename.tfvars".
func tfvarsOutputPath(jsonPath string) (string, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics
	if !strings.HasSuffix(strings.ToLower(jsonPath), ".json") {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"JSON filename required",
			fmt.Sprintf("The -json value %q must be a path ending in .json. The converted file is written next to it with a .tfvars extension.", jsonPath),
		))
		return "", diags
	}
	return jsonPath[:len(jsonPath)-len(".json")] + ".tfvars", nil
}

// jsonToHCL converts a JSON document into HCL attribute syntax suitable for
// a .tfvars file. The root value must be an object. Rendering uses hclwrite.
func jsonToHCL(src []byte) ([]byte, tfdiags.Diagnostics) {
	var diags tfdiags.Diagnostics

	src = bytes.TrimSpace(src)
	if len(src) == 0 {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Empty JSON file",
			"The JSON file has no content to convert.",
		))
		return nil, diags
	}

	ty, err := ctyjson.ImpliedType(src)
	if err != nil {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Invalid JSON",
			err.Error(),
		))
		return nil, diags
	}
	val, err := ctyjson.Unmarshal(src, ty)
	if err != nil {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"Invalid JSON",
			err.Error(),
		))
		return nil, diags
	}

	if val.IsNull() || (!val.Type().IsObjectType() && !val.Type().IsMapType()) {
		diags = diags.Append(tfdiags.Sourceless(
			tfdiags.Error,
			"JSON root must be an object",
			"A .tfvars file is a set of attribute assignments, so the JSON value must be an object.",
		))
		return nil, diags
	}

	keys := make([]string, 0, val.LengthInt())
	values := make(map[string]cty.Value, val.LengthInt())
	for it := val.ElementIterator(); it.Next(); {
		keyVal, attrVal := it.Element()
		key := keyVal.AsString()
		if !hclsyntax.ValidIdentifier(key) {
			diags = diags.Append(tfdiags.Sourceless(
				tfdiags.Error,
				"Invalid variable name",
				fmt.Sprintf("JSON object key %q is not a valid HCL identifier and cannot be written as a .tfvars attribute.", key),
			))
			return nil, diags
		}
		keys = append(keys, key)
		values[key] = attrVal
	}
	sort.Strings(keys)

	file := hclwrite.NewEmptyFile()
	body := file.Body()
	for _, key := range keys {
		body.SetAttributeRaw(key, tokensForJSONValue(values[key]))
	}

	return hclwrite.Format(file.Bytes()), nil
}

// tokensForJSONValue renders a cty value as HCL tokens. Object and map keys
// are emitted in sorted order so the .tfvars output is stable.
func tokensForJSONValue(val cty.Value) hclwrite.Tokens {
	ty := val.Type()
	switch {
	case val.IsNull() || ty.IsPrimitiveType():
		return hclwrite.TokensForValue(val)
	case ty.IsListType() || ty.IsSetType() || ty.IsTupleType():
		elems := make([]hclwrite.Tokens, 0, val.LengthInt())
		for it := val.ElementIterator(); it.Next(); {
			_, elem := it.Element()
			elems = append(elems, tokensForJSONValue(elem))
		}
		return hclwrite.TokensForTuple(elems)
	case ty.IsMapType() || ty.IsObjectType():
		keys := make([]string, 0, val.LengthInt())
		values := make(map[string]cty.Value, val.LengthInt())
		for it := val.ElementIterator(); it.Next(); {
			keyVal, attrVal := it.Element()
			key := keyVal.AsString()
			keys = append(keys, key)
			values[key] = attrVal
		}
		sort.Strings(keys)

		attrs := make([]hclwrite.ObjectAttrTokens, len(keys))
		for i, key := range keys {
			var name hclwrite.Tokens
			if hclsyntax.ValidIdentifier(key) {
				name = hclwrite.TokensForIdentifier(key)
			} else {
				name = hclwrite.TokensForValue(cty.StringVal(key))
			}
			attrs[i] = hclwrite.ObjectAttrTokens{
				Name:  name,
				Value: tokensForJSONValue(values[key]),
			}
		}
		return hclwrite.TokensForObject(attrs)
	default:
		return hclwrite.TokensForValue(val)
	}
}

func (c *ConvertCommand) Help() string {
	helpText := `
Usage: terraform [global options] convert [options]

  Converts a JSON file of values into HCL and writes a .tfvars file next
  to it. The input is given with -json=filename.json, and the result is
  written to filename.tfvars.

  A JSON object becomes HCL attribute assignments, rendered with the
  hclwrite library. Nested objects and arrays become HCL object and tuple
  expressions. The JSON root value must be an object.

  If filename.tfvars already exists, Terraform asks before replacing it.
  Answering "no" leaves the existing file unchanged. With -input=false,
  an existing file is never overwritten.

Options:

  -json=path    Path of the JSON file to convert. Required.
                Example: -json=filename.json

  -input=true   Ask for confirmation before overwriting an existing .tfvars
                file. Set to false to fail instead of prompting.

  -no-color     If specified, output won't contain any color.
`
	return strings.TrimSpace(helpText)
}

func (c *ConvertCommand) Synopsis() string {
	return "Convert a JSON file into an HCL .tfvars file"
}
