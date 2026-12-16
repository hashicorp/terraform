// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package views

import (
	"testing"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/terminal"
	"github.com/hashicorp/terraform/internal/terraform"
	"github.com/zclconf/go-cty/cty"
)

func queryOutputTestResults(rows ...cty.Value) (terraform.HookResourceIdentity, plans.QueryResults) {
	addr := addrs.Resource{Mode: addrs.ListResourceMode, Type: "test", Name: "example"}.
		Instance(addrs.NoKey).Absolute(addrs.RootModuleInstance)
	return terraform.HookResourceIdentity{Addr: addr}, plans.QueryResults{
		Value: cty.ObjectVal(map[string]cty.Value{"data": cty.TupleVal(rows)}),
	}
}

func queryOutputTestRow(displayName, key string, value cty.Value) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"display_name": cty.StringVal(displayName),
		"identity":     cty.ObjectVal(map[string]cty.Value{key: value}),
		"state":        cty.NullVal(cty.EmptyObject),
	})
}

func TestUiHookPostListQueryEscapesControls(t *testing.T) {
	streams, closeStreams := terminal.StreamsForTesting(t)
	id, results := queryOutputTestResults(
		queryOutputTestRow("primary\nbackup\r\x1b\a", "id", cty.StringVal("ordinary")),
		queryOutputTestRow("backup", "id", cty.StringVal("café\u2028\x1b")),
		queryOutputTestRow("replica", "id\t", cty.ListVal([]cty.Value{
			cty.StringVal("a\n"),
			cty.StringVal("b\u009b"),
		})),
	)
	if _, err := NewUiHook(NewView(streams)).PostListQuery(id, results, 1); err != nil {
		t.Fatal(err)
	}
	want := `list.test.example   id=ordinary          primary\nbackup\r\x1b\a
list.test.example   id=café\u2028\x1b    backup
list.test.example   id\t=[a\n,b\u009b]   replica

`
	if got := closeStreams(t).Stdout(); got != want {
		t.Errorf("output = %q; want %q", got, want)
	}
}

func TestJSONHookPostListQueryPreservesControls(t *testing.T) {
	const name, key, value = "primary\nbackup\r\x1b", "id\t", "east\u2029west\a"
	streams, closeStreams := terminal.StreamsForTesting(t)
	hook := newJSONHook(NewJSONView(NewView(streams)))
	id, results := queryOutputTestResults(queryOutputTestRow(name, key, cty.StringVal(value)))
	if _, err := hook.PostListQuery(id, results, 1); err != nil {
		t.Fatal(err)
	}
	testJSONViewOutputEquals(t, closeStreams(t).Stdout(), []map[string]interface{}{
		{
			"@level":   "info",
			"@message": "list.test.example: Result found",
			"@module":  "terraform.ui",
			"type":     "list_resource_found",
			"list_resource_found": map[string]interface{}{
				"address":          "list.test.example",
				"display_name":     name,
				"identity":         map[string]interface{}{key: value},
				"identity_version": float64(1),
				"resource_type":    "test",
			},
		},
		{
			"@level":   "info",
			"@message": "list.test.example: List complete",
			"@module":  "terraform.ui",
			"type":     "list_complete",
			"list_complete": map[string]interface{}{
				"address":       "list.test.example",
				"resource_type": "test",
				"total":         float64(1),
			},
		},
	})
}

func TestRenderQueryPolicySummaryHumanEscapesControls(t *testing.T) {
	got := renderQueryPolicySummaryHuman(PolicyQuerySummary{
		ListBlockAddress: "list.test.example",
		OverallResult:    queryPolicyResultFail,
		Results: []queryPolicyIdentityResult{
			{Identity: map[string]string{"id": "a\n"}, Result: queryPolicyResultFail},
			{Identity: map[string]string{"k\t": "a"}, Result: queryPolicyResultNA},
		},
	}, nil)
	want := `Policy results for list.test.example - Failed
  id=a\n  Failed
  k\t=a   N/A`
	if got != want {
		t.Errorf("output = %q; want %q", got, want)
	}
}
