// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package views

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/terraform/internal/addrs"
	"github.com/hashicorp/terraform/internal/command/arguments"
	viewjson "github.com/hashicorp/terraform/internal/command/views/json"
	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/terminal"
	"github.com/hashicorp/terraform/internal/terraform"
	"github.com/zclconf/go-cty/cty"
)

func queryOutputTestResults(displayName string, identity map[string]cty.Value) (terraform.HookResourceIdentity, plans.QueryResults) {
	addr := addrs.Resource{Mode: addrs.ListResourceMode, Type: "test", Name: "example"}.
		Instance(addrs.NoKey).Absolute(addrs.RootModuleInstance)
	row := cty.ObjectVal(map[string]cty.Value{
		"display_name": cty.StringVal(displayName),
		"identity":     cty.ObjectVal(identity),
		"state":        cty.NullVal(cty.EmptyObject),
	})
	return terraform.HookResourceIdentity{Addr: addr}, plans.QueryResults{
		Value: cty.ObjectVal(map[string]cty.Value{"data": cty.ListVal([]cty.Value{row})}),
	}
}

func TestUiHookPostListQueryEscapesControls(t *testing.T) {
	for _, mode := range []struct {
		name    string
		noColor bool
	}{{"color", false}, {"no-color", true}} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, displayName, key string
				value                  cty.Value
				want                   string
			}{
				{"display name", "café\n東京\r\x1b\a", "id", cty.StringVal("ordinary"), `id=ordinary   café\n東京\r\x1b\a`},
				{"identity value", "café", "id", cty.StringVal("東京\u2028\x1b"), `id=東京\u2028\x1b   café`},
				{"identity key and list", "café", "id\t", cty.ListVal([]cty.Value{cty.StringVal("東京\n"), cty.StringVal("east\u009b")}), `id\t=[東京\n,east\u009b]   café`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					streams, closeStreams := terminal.StreamsForTesting(t)
					view := NewView(streams)
					view.Configure(&arguments.View{NoColor: mode.noColor})
					id, results := queryOutputTestResults(tc.displayName, map[string]cty.Value{tc.key: tc.value})
					if _, err := NewUiHook(view).PostListQuery(id, results, 1); err != nil {
						t.Fatal(err)
					}
					want := "list.test.example   " + tc.want + "\n\n"
					if got := closeStreams(t).Stdout(); got != want {
						t.Errorf("output = %q; want %q", got, want)
					}
				})
			}
		})
	}
}

func TestJSONHookPostListQueryPreservesControls(t *testing.T) {
	const name, key, value = "café\n\r\x1b", "id\t", "東京\u2029\a"
	streams, closeStreams := terminal.StreamsForTesting(t)
	hook := newJSONHook(NewJSONView(NewView(streams)))
	id, results := queryOutputTestResults(name, map[string]cty.Value{key: cty.StringVal(value)})
	if _, err := hook.PostListQuery(id, results, 1); err != nil {
		t.Fatal(err)
	}
	output := closeStreams(t).Stdout()
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected two NDJSON records, got %q", output)
	}
	var found struct {
		Type   string               `json:"type"`
		Result viewjson.QueryResult `json:"list_resource_found"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &found); err != nil {
		t.Fatalf("invalid found record %q: %v", lines[0], err)
	}
	var gotIdentity string
	if err := json.Unmarshal(found.Result.Identity[key], &gotIdentity); err != nil {
		t.Fatalf("invalid identity in %q: %v", lines[0], err)
	}
	if found.Type != "list_resource_found" || found.Result.Address != id.Addr.String() ||
		found.Result.IdentityVersion != 1 || found.Result.DisplayName != name || gotIdentity != value {
		t.Errorf("unexpected found record %q", lines[0])
	}
	var complete struct {
		Type   string                 `json:"type"`
		Result viewjson.QueryComplete `json:"list_complete"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &complete); err != nil {
		t.Fatalf("invalid complete record %q: %v", lines[1], err)
	}
	if complete.Type != "list_complete" || complete.Result.Address != id.Addr.String() || complete.Result.Total != 1 {
		t.Errorf("unexpected complete record %q", lines[1])
	}
}

func TestRenderQueryPolicySummaryHumanEscapesControls(t *testing.T) {
	for _, mode := range []struct {
		name    string
		noColor bool
	}{{"color", false}, {"no-color", true}} {
		t.Run(mode.name, func(t *testing.T) {
			view := NewView(&terminal.Streams{})
			view.Configure(&arguments.View{NoColor: mode.noColor})
			got := renderQueryPolicySummaryHuman(PolicyQuerySummary{
				ListBlockAddress: "list.test.example",
				OverallResult:    queryPolicyResultFail,
				Results: []queryPolicyIdentityResult{
					{Identity: map[string]string{"id": "é\n"}, Result: queryPolicyResultFail},
					{Identity: map[string]string{"k\t": "a"}, Result: queryPolicyResultNA},
				},
			}, view.colorize)
			failed := "Failed"
			if !mode.noColor {
				failed = view.colorize.Color("[red]Failed[reset]")
			}
			want := "Policy results for list.test.example - " + failed + "\n" +
				`  id=é\n  ` + failed + "\n" + `  k\t=a   N/A`
			if got != want {
				t.Errorf("output = %q; want %q", got, want)
			}
		})
	}
}
