// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package jsonformat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/terraform/internal/command/jsonplan"
	"github.com/hashicorp/terraform/internal/plans"
)

// A resource instance index is arbitrary JSON in the plan file, so it can
// contain a number that cannot be decoded into a float64 (for example 1e999).
// resourceChangeComment must fall back to the generic comment in that case
// instead of panicking.
func TestResourceChangeComment_undecodableIndex(t *testing.T) {
	change := jsonplan.ResourceChange{
		Address:      "test_instance.foo",
		Index:        json.RawMessage(`1e999`),
		ActionReason: jsonplan.ResourceInstanceDeleteBecauseWrongRepetition,
	}

	got := resourceChangeComment(change, plans.Delete, proposedChange)
	if !strings.Contains(got, "because resource uses count or for_each") {
		t.Fatalf("expected generic comment for undecodable index, got:\n%s", got)
	}
}
