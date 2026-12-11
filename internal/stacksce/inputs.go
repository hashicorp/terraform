// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"fmt"
	"sort"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/msgpack"

	"github.com/hashicorp/terraform/internal/lang/marks"
	"github.com/hashicorp/terraform/internal/rpcapi/terraform1/stacks"
	"github.com/hashicorp/terraform/internal/stacks/stackdeploycfg"
	"github.com/hashicorp/terraform/internal/stacksce/stacksce1"
)

// InputsToProto encodes evaluated deployment inputs for the PlanStackChanges and ApplyStackChanges RPCs.
func InputsToProto(inputs map[string]stackdeploycfg.InputValue) (map[string]*stacks.DynamicValueWithSource, error) {
	ret := make(map[string]*stacks.DynamicValueWithSource, len(inputs))
	for name, iv := range inputs {
		dv, err := stacks.ToDynamicValue(iv.Value, cty.DynamicPseudoType)
		if err != nil {
			return nil, fmt.Errorf("encoding input variable %q: %w", name, err)
		}
		ret[name] = &stacks.DynamicValueWithSource{
			Value:       dv,
			SourceRange: rangeToProto(iv.Range),
		}
	}
	return ret, nil
}

// OutputValue is the current value of one of the root stack's output values.
type OutputValue struct {
	Name      string
	Value     cty.Value
	Sensitive bool

	// PreviouslyNull is true if the output had no value (it was absent or
	// null) before the operation that produced Value.
	PreviouslyNull bool
}

// IsUnsetNoChange returns true if the output was null before and is still
// null. HCP Terraform omits these from the outputs it shows for an apply
// step; they typically come from outputs that refer to deferred components
// whose values aren't known yet.
func (o OutputValue) IsUnsetNoChange() bool {
	return o.PreviouslyNull && o.Value.IsNull()
}

// StateOutputs returns the root stack output values recorded in a
// deployment's state descriptions.
func StateOutputs(state *stacksce1.StackState) ([]OutputValue, error) {
	var ret []OutputValue
	for _, desc := range state.Descriptions {
		ov, ok := desc.Description.(*stacks.AppliedChange_ChangeDescription_OutputValue)
		if !ok || ov.OutputValue.NewValue == nil {
			continue
		}
		v, err := msgpack.Unmarshal(ov.OutputValue.NewValue.Msgpack, cty.DynamicPseudoType)
		if err != nil {
			return nil, fmt.Errorf("decoding output value %q: %w", ov.OutputValue.Name, err)
		}
		sensitive := len(ov.OutputValue.NewValue.Sensitive) > 0
		if sensitive {
			v = v.Mark(marks.Sensitive)
		}
		ret = append(ret, OutputValue{Name: ov.OutputValue.Name, Value: v, Sensitive: sensitive})
	}
	sort.Slice(ret, func(i, j int) bool { return ret[i].Name < ret[j].Name })
	return ret, nil
}

// StateResourceCount returns the number of resource instance objects
// recorded in a deployment's state descriptions.
func StateResourceCount(state *stacksce1.StackState) int {
	count := 0
	for _, desc := range state.Descriptions {
		if _, ok := desc.Description.(*stacks.AppliedChange_ChangeDescription_ResourceInstance); ok {
			count++
		}
	}
	return count
}
